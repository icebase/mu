package app

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	pb "github.com/icebase/mu/proto/v1"
	"github.com/p4gefau1t/trojan-go/common"
	handlercmd "github.com/v2fly/v2ray-core/v5/app/proxyman/command"
	statsmanager "github.com/v2fly/v2ray-core/v5/app/stats"
	statscmd "github.com/v2fly/v2ray-core/v5/app/stats/command"
	"github.com/v2fly/v2ray-core/v5/common/protocol"
	"github.com/v2fly/v2ray-core/v5/common/serial"
	"github.com/v2fly/v2ray-core/v5/common/uuid"
	"github.com/v2fly/v2ray-core/v5/proxy/vless"
	"github.com/v2fly/v2ray-core/v5/proxy/vmess"
	"github.com/v2fly/v2ray-core/v5/proxy/vmess/aead"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	rotationX = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	rotationY = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	rotationZ = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
)

// rotationBackend serves AlterInbound with the real upstream credential validators, which index
// credentials by UUID, and can fail removals of one email.
type rotationBackend struct {
	handlercmd.UnimplementedHandlerServiceServer
	vless *vless.Validator
	vmess *vmess.TimedUserValidator

	mu         sync.Mutex
	emails     map[string]bool
	failRemove string
	removes    int
}

func (s *rotationBackend) AlterInbound(_ context.Context, req *handlercmd.AlterInboundRequest) (*handlercmd.AlterInboundResponse, error) {
	op, err := serial.GetInstanceOf(req.Operation)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch v := op.(type) {
	case *handlercmd.AddUserOperation:
		user, err := v.User.ToMemoryUser()
		if err != nil {
			return nil, err
		}
		if s.emails[user.Email] {
			return nil, fmt.Errorf("User %s already exists.", user.Email) //nolint:staticcheck // Upstream message.
		}
		s.emails[user.Email] = true
		if s.vless != nil {
			return &handlercmd.AlterInboundResponse{}, s.vless.Add(user)
		}
		return &handlercmd.AlterInboundResponse{}, s.vmess.Add(user)
	case *handlercmd.RemoveUserOperation:
		s.removes++
		if v.Email == s.failRemove {
			return nil, status.Error(codes.Unavailable, "injected removal failure")
		}
		if !s.emails[v.Email] {
			return nil, fmt.Errorf("User %s not found.", v.Email) //nolint:staticcheck // Upstream message.
		}
		delete(s.emails, v.Email)
		if s.vless != nil {
			return &handlercmd.AlterInboundResponse{}, s.vless.Del(v.Email)
		}
		s.vmess.Remove(v.Email)
	}
	return &handlercmd.AlterInboundResponse{}, nil
}

func (s *rotationBackend) setFailRemove(email string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failRemove = email
}

// owner returns the email authenticated by a UUID, or "" when it is rejected.
func (s *rotationBackend) owner(t *testing.T, id string) string {
	t.Helper()
	parsed, err := uuid.ParseString(id)
	if err != nil {
		t.Fatal(err)
	}
	var user *protocol.MemoryUser
	if s.vless != nil {
		user = s.vless.Get(parsed)
	} else {
		var key [16]byte
		copy(key[:], protocol.NewID(parsed).CmdKey())
		authID := aead.CreateAuthID(key[:], time.Now().Unix())
		user, _, _ = s.vmess.GetAEAD(authID[:])
	}
	if user == nil {
		return ""
	}
	return strings.TrimSuffix(user.Email, vlessEmailSuffix)
}

func forEachRotationBackend(t *testing.T, run func(*testing.T, *v2flySync, *rotationBackend)) {
	for _, name := range []string{protocolV2Fly, protocolVLESS} {
		t.Run(name, func(t *testing.T) {
			backend := &rotationBackend{emails: make(map[string]bool)}
			if name == protocolVLESS {
				backend.vless = new(vless.Validator)
			} else {
				backend.vmess = vmess.NewTimedUserValidator(protocol.DefaultIDHash)
				t.Cleanup(func() { _ = backend.vmess.Close() })
			}
			stats, err := statsmanager.NewManager(context.Background(), &statsmanager.Config{})
			if err != nil {
				t.Fatal(err)
			}
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			server := grpc.NewServer()
			handlercmd.RegisterHandlerServiceServer(server, backend)
			statscmd.RegisterStatsServiceServer(server, statscmd.NewStatsServer(stats))
			t.Cleanup(server.Stop)
			go func() { _ = server.Serve(listener) }()
			var syncer *v2flySync
			if name == protocolVLESS {
				syncer, err = newVlessSync(listener.Addr().String(), "vless", newMemoryState())
			} else {
				syncer, err = newV2flySync(listener.Addr().String(), newMemoryState())
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = syncer.Close() })
			run(t, syncer, backend)
		})
	}
}

func rotationUser(id int64, email, uuid string) *pb.User {
	return &pb.User{Id: id, Enable: 1, V2RayUser: &pb.VUser{Uuid: uuid, Email: email}}
}

func assertOwners(t *testing.T, backend *rotationBackend, want map[string]string) {
	t.Helper()
	for id, email := range want {
		if got := backend.owner(t, id); got != email {
			t.Errorf("UUID %s authenticates %q, want %q", id, got, email)
		}
	}
}

// captureLogs redirects the default logger for the duration of the test.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(original) })
	return &logs
}

func assertReplacementLogs(t *testing.T, logs *bytes.Buffer, protocol string, userIDs ...int64) {
	t.Helper()
	output := logs.String()
	if got := strings.Count(output, "user credential replaced"); got != len(userIDs) {
		t.Errorf("replacement logs = %d, want %d:\n%s", got, len(userIDs), output)
	}
	for _, id := range userIDs {
		if !strings.Contains(output, fmt.Sprintf("protocol=%s user_id=%d\n", protocol, id)) {
			t.Errorf("missing replacement log for user %d:\n%s", id, output)
		}
	}
	for _, secret := range []string{rotationX, rotationY, rotationZ} {
		if strings.Contains(output, secret) {
			t.Error("a UUID was written to the log")
		}
	}
}

func TestV2RayUUIDSwapKeepsBothUsersAuthorized(t *testing.T) {
	forEachRotationBackend(t, func(t *testing.T, syncer *v2flySync, backend *rotationBackend) {
		ctx := context.Background()
		logs := captureLogs(t)
		if err := syncer.Sync(ctx, []*pb.User{rotationUser(1, "a@x", rotationX), rotationUser(2, "b@x", rotationY)}); err != nil {
			t.Fatal(err)
		}
		assertReplacementLogs(t, logs, syncer.Name())
		backend.mu.Lock()
		backend.removes = 0
		backend.mu.Unlock()
		// A swap breaks one of the users in either processing order unless both are removed first.
		swapped := []*pb.User{rotationUser(1, "a@x", rotationY), rotationUser(2, "b@x", rotationX)}
		for range 2 {
			if err := syncer.Sync(ctx, swapped); err != nil {
				t.Fatal(err)
			}
			assertOwners(t, backend, map[string]string{rotationY: "a@x", rotationX: "b@x"})
		}
		// Logged once per rotated user, not again by the unchanged second sync.
		assertReplacementLogs(t, logs, syncer.Name(), 1, 2)
		backend.mu.Lock()
		defer backend.mu.Unlock()
		if backend.removes != 2 {
			t.Errorf("removals = %d, want one per rotated user", backend.removes)
		}
	})
}

func TestV2RayUUIDHandoffWaitsForFailedRemoval(t *testing.T) {
	forEachRotationBackend(t, func(t *testing.T, syncer *v2flySync, backend *rotationBackend) {
		ctx := context.Background()
		if err := syncer.Sync(ctx, []*pb.User{rotationUser(1, "a@x", rotationX), rotationUser(2, "b@x", rotationY)}); err != nil {
			t.Fatal(err)
		}
		failing := "a@x"
		if syncer.Name() == protocolVLESS {
			failing += vlessEmailSuffix
		}
		backend.setFailRemove(failing)
		// The UUID is reused with different formatting; both spellings are the same credential.
		next := []*pb.User{rotationUser(1, "a@x", rotationZ), rotationUser(2, "b@x", strings.ToUpper(rotationX))}
		if err := syncer.Sync(ctx, next); err == nil {
			t.Fatal("failed removal was not reported")
		}
		// X still belongs to A, so B must keep its old credential instead of sharing X.
		assertOwners(t, backend, map[string]string{rotationX: "a@x", rotationY: "b@x", rotationZ: ""})

		backend.setFailRemove("")
		if err := syncer.Sync(ctx, next); err != nil {
			t.Fatal(err)
		}
		assertOwners(t, backend, map[string]string{rotationX: "b@x", rotationY: "", rotationZ: "a@x"})
	})
}

func TestTrojanUUIDRotationReplacesCredentialAndBillsBothToSameUser(t *testing.T) {
	syncer, auth := realTrojanForReview(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	logs := captureLogs(t)
	if err := syncer.Sync(ctx, []*pb.User{rotationUser(1, "a@x", rotationX)}); err != nil {
		t.Fatal(err)
	}
	_, old := auth.AuthUser(common.SHA224String(rotationX))
	if old == nil {
		t.Fatal("initial credential was not installed")
	}
	old.AddTraffic(0, 100)
	assertReplacementLogs(t, logs, protocolTrojan)

	next := []*pb.User{rotationUser(1, "a@x", rotationY)}
	if err := syncer.Sync(ctx, next); err != nil {
		t.Fatal(err)
	}
	assertReplacementLogs(t, logs, protocolTrojan, 1)
	if valid, _ := auth.AuthUser(common.SHA224String(rotationX)); valid {
		t.Error("old UUID is still authorized")
	}
	valid, current := auth.AuthUser(common.SHA224String(rotationY))
	if !valid {
		t.Fatal("new UUID is not authorized")
	}
	// The final interval of the old credential is queued before its counter is destroyed.
	pending := syncer.state.snapshot().Pending
	if len(pending) != 1 || len(pending[0].Logs) != 1 {
		t.Fatalf("pending batches = %v, want one final log", pending)
	}
	if log := pending[0].Logs[0]; log.UserId != 1 || log.Uuid != rotationX || log.U+log.D != 100 {
		t.Errorf("final traffic misattributed: %v", log)
	}
	current.AddTraffic(0, 5)
	traffic, err := syncer.GetTraffic(ctx, next)
	if err != nil || len(traffic) != 1 || traffic[0].UserId != 1 || traffic[0].Uuid != rotationY || traffic[0].U+traffic[0].D != 5 {
		t.Errorf("new credential traffic misattributed: %v, %v", traffic, err)
	}
}
