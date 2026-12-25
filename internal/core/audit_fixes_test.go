package core

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/TorstenDittmann/sbx/internal/driver"
)

// A client that hangs up while the driver creates the container must not
// leave the sandbox in creating, where it counts against the quota.
func TestCreateFinishesWhenClientLeaves(t *testing.T) {
	h := newIdleHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.fd.OnCreate = func(driver.SandboxSpec) { cancel() }
	sb, err := h.mgr.Create(ctx, h.actor, CreateInput{Image: "alpine:3.20"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if got := h.get(t, sb.ID); got.Status != "running" {
		t.Fatalf("status %s, want running", got.Status)
	}
}

// A read-only key may look at a paused sandbox but not wake it, and may not
// stat or watch the kernel's files.
func TestReadOnlyKeyDoesNotWakeOrReachKernelFiles(t *testing.T) {
	h := newIdleHarness(t)
	ctx := context.Background()
	sb, err := h.mgr.Create(ctx, h.actor, CreateInput{
		Image: "alpine:3.20", TTLSeconds: intPtr(3600), IdleTimeoutSeconds: intPtr(30), IdleAction: IdlePause,
	})
	if err != nil {
		t.Fatal(err)
	}
	reader := h.actor
	reader.ReadOnly = true

	for _, p := range []string{"/proc/1/environ", "/sys", "/dev/null"} {
		if _, err := h.mgr.StatFile(ctx, reader, sb.ID, p); !isKind(err, "forbidden") {
			t.Errorf("stat %s with read key: %v, want forbidden", p, err)
		}
		wctx, wcancel := context.WithTimeout(ctx, 2*time.Second)
		werr := h.mgr.Watch(wctx, reader, sb.ID, p, false, func(driver.FileEvent) error { return nil })
		wcancel()
		if !isKind(werr, "forbidden") {
			t.Errorf("watch %s with read key: %v, want forbidden", p, werr)
		}
	}

	h.cur = h.cur.Add(31 * time.Second)
	h.sweep(t)
	if got := h.get(t, sb.ID); got.Status != "paused" {
		t.Fatalf("status %s", got.Status)
	}
	if _, err := h.mgr.ReadFile(ctx, reader, sb.ID, "/workspace/x"); !isKind(err, "conflict") {
		t.Fatalf("read key on a paused sandbox: %v, want conflict", err)
	}
	if got := h.get(t, sb.ID); got.Status != "paused" {
		t.Fatalf("read key woke the sandbox: %s", got.Status)
	}
	// The owner still wakes it.
	if _, err := h.mgr.Exec(ctx, h.actor, sb.ID, ExecInput{Cmd: []string{"true"}}); err != nil {
		t.Fatalf("exec should resume: %v", err)
	}
}

// Deleting a sandbox drops its preview stream counters and byte budgets.
func TestDropPreviewsForgetsCounters(t *testing.T) {
	h := newIdleHarness(t)
	ctx := context.Background()
	sb, err := h.mgr.Create(ctx, h.actor, CreateInput{Image: "alpine:3.20", EgressKbps: intPtr(1000), Network: "full"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.mgr.CreatePreview(ctx, h.actor, sb.ID, 3000, false); err != nil {
		t.Fatal(err)
	}
	if err := h.mgr.AcquirePreview(sb.ID); err != nil {
		t.Fatal(err)
	}
	h.mgr.ThrottlePreview(sb.ID, 10)
	if _, err := h.mgr.Delete(ctx, h.actor, sb.ID); err != nil {
		t.Fatal(err)
	}
	h.mgr.ReleasePreview(sb.ID)
	h.mgr.mu.Lock()
	defer h.mgr.mu.Unlock()
	if _, ok := h.mgr.streams[sb.ID]; ok {
		t.Error("stream counter kept after delete")
	}
	if _, ok := h.mgr.budgets[sb.ID]; ok {
		t.Error("byte budget kept after delete")
	}
}

func isKind(err error, code string) bool {
	var e *OpError
	return errors.As(err, &e) && e.Code == code
}
