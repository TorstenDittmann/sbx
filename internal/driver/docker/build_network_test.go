package docker

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/TorstenDittmann/sbx/internal/driver"
)

// Template RUN steps run on the sbx bridge behind the egress baseline by
// default, so they cannot reach cloud metadata or private ranges; none
// and bridge are explicit choices.
func TestBuildNetwork(t *testing.T) {
	fd, sock := startFakeDaemon(t)
	cli, err := NewClient(sock)
	if err != nil {
		t.Fatal(err)
	}
	fd.mu.Lock()
	fd.images["alpine:3.20"] = true
	fd.mu.Unlock()
	var scripts []string
	d := NewWithClient(Options{Name: "docker", ScriptRunner: func(_ context.Context, s string) error {
		scripts = append(scripts, s)
		return nil
	}}, cli)
	ctx := context.Background()
	for _, tc := range []struct{ network, want string }{
		{"", sandboxNetwork},
		{driver.BuildNetSandbox, sandboxNetwork},
		{driver.BuildNetNone, "none"},
		{driver.BuildNetBridge, ""},
	} {
		tag := "sbx-template:net-" + tc.network
		if err := d.BuildImage(ctx, driver.BuildSpec{Tag: tag, Base: "alpine:3.20", Run: []string{"true"}, Network: tc.network}); err != nil {
			t.Fatalf("%q: %v", tc.network, err)
		}
		fd.mu.Lock()
		got := fd.buildNetworks[tag]
		fd.mu.Unlock()
		if got != tc.want {
			t.Fatalf("network %q built with networkmode %q, want %q", tc.network, got, tc.want)
		}
	}
	if len(scripts) == 0 || !strings.Contains(scripts[0], "169.254.0.0/16") {
		t.Fatalf("egress baseline not installed before the build: %q", scripts)
	}

	// Without the baseline, a sandbox-network build refuses to run.
	refuse := NewWithClient(Options{Name: "docker", ScriptRunner: func(context.Context, string) error {
		return errors.New("no iptables")
	}}, cli)
	err = refuse.BuildImage(ctx, driver.BuildSpec{Tag: "sbx-template:refused", Base: "alpine:3.20", Run: []string{"true"}})
	if !errors.Is(err, driver.ErrImage) || !strings.Contains(err.Error(), "build network") {
		t.Fatalf("got %v, want a build network error", err)
	}
	fd.mu.Lock()
	_, built := fd.buildNetworks["sbx-template:refused"]
	fd.mu.Unlock()
	if built {
		t.Fatal("build ran without the egress baseline")
	}
}
