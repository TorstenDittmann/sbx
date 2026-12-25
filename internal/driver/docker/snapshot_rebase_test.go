package docker

import (
	"context"
	"reflect"
	"testing"

	"github.com/TorstenDittmann/sbx/internal/driver"
)

// Hibernating a sandbox that already runs from a snapshot builds from the
// origin image instead of committing on top of the old snapshot, so the
// layer count and the number of /workspace copies stay fixed.
func TestSnapshotRebasesOnOrigin(t *testing.T) {
	fd, sock := startFakeDaemon(t)
	cli, err := NewClient(sock)
	if err != nil {
		t.Fatal(err)
	}
	d := NewWithClient(Options{Name: "docker", UID: 1000, GID: 1000, ReadOnlyRootfs: true, MaxOutputBytes: 1 << 20}, cli)
	ctx := context.Background()
	h, err := d.Create(ctx, driver.SandboxSpec{ID: "sbx_rebase0000000001", Image: "alpine:3.20", CPU: 0.5, MemoryMB: 64, DiskMB: 32, PIDs: 64})
	if err != nil {
		t.Fatal(err)
	}
	prev := "sbx-template:snap_00000000000000a1"
	fd.mu.Lock()
	fd.images[prev] = true
	fd.imageLabels = map[string]map[string]string{prev: {labelSnapshotWorkspace: "/var/lib/sbx-snapshot/snap_00000000000000a1"}}
	commits := len(fd.commits)
	fd.mu.Unlock()

	tag := "sbx-template:snap_00000000000000a2"
	if err := d.Snapshot(ctx, h.ID, driver.SnapshotSpec{Tag: tag, Base: prev, Workspace: true, Origin: "alpine:3.20"}); err != nil {
		t.Fatal(err)
	}
	fd.mu.Lock()
	names := fd.builds[tag]
	newCommits := len(fd.commits) - commits
	fd.mu.Unlock()
	if newCommits != 0 {
		t.Fatalf("committed %d times; a rebased snapshot needs no commit", newCommits)
	}
	seed := "/var/lib/sbx-snapshot/snap_00000000000000a2"
	want := "Dockerfile:FROM alpine:3.20\nLABEL sbx.snapshot.workspace=\"" + seed + "\" sbx.build=\"1\"\nCOPY --chown=1000:1000 workspace/ " + seed + "/\n"
	if len(names) == 0 || names[0] != want {
		t.Fatalf("context %q", names)
	}

	// An origin that is itself a snapshot (a fork) has its seed dropped.
	fork := "sbx-template:snap_00000000000000f0"
	fd.mu.Lock()
	fd.images[fork] = true
	fd.imageLabels[fork] = map[string]string{labelSnapshotWorkspace: "/var/lib/sbx-snapshot/snap_00000000000000f0"}
	fd.mu.Unlock()
	if err := d.Snapshot(ctx, h.ID, driver.SnapshotSpec{Tag: tag + "b", Base: prev, Origin: fork}); err != nil {
		t.Fatal(err)
	}
	fd.mu.Lock()
	names = fd.builds[tag+"b"]
	fd.mu.Unlock()
	want = "Dockerfile:FROM " + fork + "\nUSER root\nRUN rm -rf /var/lib/sbx-snapshot\nLABEL sbx.snapshot.workspace=\"\" sbx.build=\"1\"\n"
	if !reflect.DeepEqual(names, []string{want}) {
		t.Fatalf("fork context %q", names)
	}

	// A missing origin, or a writable rootfs, falls back to the commit.
	if err := d.Snapshot(ctx, h.ID, driver.SnapshotSpec{Tag: tag + "c", Base: prev, Workspace: true, Origin: "gone:1"}); err != nil {
		t.Fatal(err)
	}
	fd.mu.Lock()
	fallback := len(fd.commits) - commits
	fd.mu.Unlock()
	if fallback != 1 {
		t.Fatalf("missing origin: %d commits, want 1", fallback)
	}
	rw := NewWithClient(Options{Name: "docker", UID: 1000, GID: 1000, MaxOutputBytes: 1 << 20}, cli)
	if err := rw.Snapshot(ctx, h.ID, driver.SnapshotSpec{Tag: tag + "d", Base: prev, Workspace: true, Origin: "alpine:3.20"}); err != nil {
		t.Fatal(err)
	}
	fd.mu.Lock()
	fallback = len(fd.commits) - commits
	fd.mu.Unlock()
	if fallback != 2 {
		t.Fatalf("writable rootfs: %d commits, want 2", fallback)
	}
}
