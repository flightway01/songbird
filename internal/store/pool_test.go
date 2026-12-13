package store

import (
	"context"
	"errors"
	"io/fs"
	"sync"
	"testing"
	"time"
)

func TestInviteIsSingleUseAndExpires(t *testing.T) {
	t.Parallel()
	s := open(t, t.TempDir())
	ctx := context.Background()
	now := time.Now()
	if err := s.CreateInvite(ctx, Invite{TokenHash: []byte("a"), Name: "n", Approve: true, Created: now, Expires: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateInvite(ctx, Invite{TokenHash: []byte("b"), Created: now, Expires: now.Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	// Concurrent use: exactly one wins.
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if inv, err := s.UseInvite(ctx, []byte("a"), "m1", now); err == nil {
				mu.Lock()
				wins++
				mu.Unlock()
				if !inv.Approve || inv.Name != "n" {
					t.Errorf("invite = %+v", inv)
				}
			} else if !errors.Is(err, ErrUsed) {
				t.Errorf("err = %v", err)
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("wins = %d, want 1", wins)
	}
	if _, err := s.UseInvite(ctx, []byte("b"), "m2", now.Add(2*time.Second)); !errors.Is(err, ErrExpired) {
		t.Errorf("expired: %v", err)
	}
	if _, err := s.UseInvite(ctx, []byte("zz"), "m2", now); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown: %v", err)
	}
}

func TestMachineLifecycleAndModels(t *testing.T) {
	t.Parallel()
	s := open(t, t.TempDir())
	ctx := context.Background()
	now := time.Now()
	if err := s.CreateMachine(ctx, Machine{ID: "m1", Name: "a", Class: "laptop", Status: MachinePending, Created: now}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateMachine(ctx, Machine{ID: "m1", Status: MachinePending, Created: now}); !errors.Is(err, ErrExists) {
		t.Errorf("dup: %v", err)
	}
	if err := s.SetMachineStatus(ctx, "m1", MachineApproved, now); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMachineCert(ctx, "m1", "ab", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.TouchMachine(ctx, "m1", "server", "h", now); err != nil {
		t.Fatal(err)
	}
	m, err := s.GetMachine(ctx, "m1")
	if err != nil || m.Status != MachineApproved || m.CertSerial != "ab" || m.Class != "server" || m.LastSeen.IsZero() {
		t.Fatalf("machine = %+v, %v", m, err)
	}
	if err := s.SetMachineStatus(ctx, "m1", MachineRevoked, now); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMachineStatus(ctx, "m1", MachineApproved, now); !errors.Is(err, ErrUsed) {
		t.Errorf("approve revoked: %v", err)
	}
	if err := s.SetMachineStatus(ctx, "nope", MachineRevoked, now); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown: %v", err)
	}
	if err := s.SetMachineStatus(ctx, "m1", "weird", now); err == nil {
		t.Error("bad status accepted")
	}
	list, _ := s.ListMachines(ctx)
	if len(list) != 1 || list[0].Status != MachineRevoked {
		t.Errorf("list = %+v", list)
	}

	if err := s.PutModel(ctx, Model{Name: "x", SHA256: "h1", Size: 3, Path: "/p", Created: now}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutModel(ctx, Model{Name: "x", SHA256: "h2", Size: 4, Path: "/q", Created: now}); err != nil {
		t.Fatal(err)
	}
	ms, _ := s.ListModels(ctx)
	if len(ms) != 1 || ms[0].SHA256 != "h2" {
		t.Errorf("models = %+v", ms)
	}
	if _, err := s.GetModelByHash(ctx, "h1"); !errors.Is(err, ErrNotFound) {
		t.Errorf("old hash: %v", err)
	}
	if m, err := s.GetModelByHash(ctx, "h2"); err != nil || m.Path != "/q" {
		t.Errorf("by hash: %+v %v", m, err)
	}
}

// migrationCount is the number of embedded migrations.
func migrationCount(t *testing.T) int {
	t.Helper()
	names, err := fs.Glob(migrationFS, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	return len(names)
}
