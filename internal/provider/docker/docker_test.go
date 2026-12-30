package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/seyhachhorn-dev/rewind/internal/provider"
)

// Fixtures modeled on real `docker compose` v5 output. The config contains
// an interpolated secret that must never reach the captured state.
const configJSON = `{
  "name": "app",
  "services": {
    "db": {
      "image": "postgres:17",
      "environment": {"POSTGRES_PASSWORD": "super-secret-pw"},
      "healthcheck": {"test": ["CMD", "pg_isready"]},
      "ports": [{"host_ip": "127.0.0.1", "target": 5432, "published": "5432", "protocol": "tcp"}]
    },
    "api": {"build": {"context": "."}, "image": "app-api", "environment": {"API_TOKEN": "tok-123"}},
    "cache": {"image": "redis:7"}
  }
}`

const psNDJSON = `{"ID":"aaa111","Name":"app-db-1","Service":"db","State":"running","Health":"healthy"}
{"ID":"bbb222","Name":"app-cache-1","Service":"cache","State":"exited","Health":""}
`

const imagesJSON = `[{"ID":"sha256:1111111111111111aaaa","ContainerName":"app-db-1"},{"ID":"sha256:2222222222222222bbbb","ContainerName":"app-cache-1"}]`

type fake struct {
	responses map[string]string // key: first 2 args joined
	errs      map[string]error
	calls     [][]string
}

func (f *fake) run(_ context.Context, _ string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, args)
	key := strings.Join(args[:min(2, len(args))], " ")
	if err := f.errs[key]; err != nil {
		return nil, err
	}
	return []byte(f.responses[key]), nil
}

func newFake() *fake {
	return &fake{
		responses: map[string]string{"compose config": configJSON, "compose ps": psNDJSON, "compose images": imagesJSON},
		errs:      map[string]error{},
	}
}

func capture(t *testing.T, f *fake) *State {
	t.Helper()
	c, err := NewWithRunner(f.run).Capture(context.Background(), provider.Env{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	data := c.State
	if strings.Contains(string(data), "super-secret-pw") || strings.Contains(string(data), "tok-123") {
		t.Fatalf("captured state contains a secret: %s", data)
	}
	st, err := decodeState(data)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestCapture(t *testing.T) {
	st := capture(t, newFake())
	if st.Project != "app" || !st.DaemonAvailable || len(st.Services) != 3 {
		t.Fatalf("state = %+v", st)
	}
	by := index(st)
	db := by["db"]
	if !db.Running() || db.Health != "healthy" || db.ImageID != "sha256:1111111111111111aaaa" || !db.Healthcheck {
		t.Errorf("db = %+v", db)
	}
	if len(db.Ports) != 1 || db.Ports[0] != "127.0.0.1:5432->5432/tcp" {
		t.Errorf("db ports = %v", db.Ports)
	}
	if !by["api"].Build || by["api"].State != "" {
		t.Errorf("api = %+v", by["api"])
	}
	if by["cache"].Running() {
		t.Error("cache should be stopped")
	}
}

func TestCaptureOrphansDoNotLoseState(t *testing.T) {
	// Orphan containers listed before regular ones force the services
	// slice to grow; state recorded afterwards must not be lost.
	f := newFake()
	f.responses["compose ps"] = `{"ID":"o1","Name":"app-old1-1","Service":"old1","State":"exited"}
{"ID":"o2","Name":"app-old2-1","Service":"old2","State":"exited"}
{"ID":"o3","Name":"app-old3-1","Service":"old3","State":"exited"}
{"ID":"aaa111","Name":"app-db-1","Service":"db","State":"running","Health":"healthy"}
{"ID":"bbb222","Name":"app-cache-1","Service":"cache","State":"running"}
`
	by := index(capture(t, f))
	if len(by) != 6 || !by["db"].Running() || by["db"].ContainerID != "aaa111" || !by["cache"].Running() || !by["old2"].Orphan {
		t.Errorf("services = %+v", by)
	}
}

func TestCaptureDaemonDown(t *testing.T) {
	f := newFake()
	f.errs["compose ps"] = errors.New("Cannot connect to the Docker daemon")
	c, err := NewWithRunner(f.run).Capture(context.Background(), provider.Env{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	st, _ := decodeState(c.State)
	if st.DaemonAvailable || len(st.Services) != 3 || len(c.Warnings) != 1 {
		t.Errorf("state=%+v warnings=%v", st, c.Warnings)
	}
}

func TestCaptureInvalidComposeFile(t *testing.T) {
	f := newFake()
	f.errs["compose config"] = errors.New("yaml: line 3: mapping values are not allowed")
	if _, err := NewWithRunner(f.run).Capture(context.Background(), provider.Env{Root: t.TempDir()}); err == nil {
		t.Fatal("expected error")
	}
}

func TestDecodeLinesAcceptsBothFormats(t *testing.T) {
	a, err := decodeLines[psEntry]([]byte(`[{"ID":"x"},{"ID":"y"}]`))
	if err != nil || len(a) != 2 {
		t.Errorf("array: %v %v", a, err)
	}
	b, err := decodeLines[psEntry]([]byte("{\"ID\":\"x\"}\n\n{\"ID\":\"y\"}\n"))
	if err != nil || len(b) != 2 {
		t.Errorf("lines: %v %v", b, err)
	}
	c, err := decodeLines[psEntry]([]byte("  \n"))
	if err != nil || len(c) != 0 {
		t.Errorf("empty: %v %v", c, err)
	}
}

func TestDetect(t *testing.T) {
	dir := t.TempDir()
	p := New()
	if ok, _ := p.Detect(context.Background(), provider.Env{Root: dir}); ok {
		t.Error("detected without compose file")
	}
	os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte("services: {}\n"), 0o644)
	if ok, err := p.Detect(context.Background(), provider.Env{Root: dir}); !ok || err != nil {
		t.Errorf("Detect = %v, %v", ok, err)
	}
}

func TestCompare(t *testing.T) {
	snap := &State{DaemonAvailable: true, Services: []Service{
		{Name: "db", Image: "postgres:16", State: "running", ImageID: "sha256:a"},
		{Name: "cache", Image: "redis:7", State: "running", ImageID: "sha256:b"},
		{Name: "old", Image: "x"},
	}}
	cur := &State{DaemonAvailable: true, Services: []Service{
		{Name: "db", Image: "postgres:17", State: "running", ImageID: "sha256:c"},
		{Name: "cache", Image: "redis:7", State: "exited", ImageID: "sha256:z"},
		{Name: "new", Image: "y"},
	}}
	var got []string
	for _, c := range compare(snap, cur) {
		got = append(got, c.Subject+": "+c.Detail)
	}
	want := []string{
		"service cache: image redis:7 is now a different build (b → z)",
		"service cache: running → stopped",
		"service db: image postgres:16 → postgres:17",
		"service new: added to the compose file",
		"service old: removed from the compose file",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("compare:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// Without runtime information on one side, only configuration is compared.
	snap.DaemonAvailable = false
	for _, c := range compare(snap, cur) {
		if strings.Contains(c.Detail, "running") || strings.Contains(c.Detail, "build") {
			t.Errorf("runtime change reported without runtime info: %v", c)
		}
	}
}

func TestCompareOrphans(t *testing.T) {
	snap := &State{DaemonAvailable: true, Services: []Service{{Name: "db", Image: "x", State: "running"}}}
	cur := &State{DaemonAvailable: true, Services: []Service{
		{Name: "db", Image: "x", State: "running"},
		{Name: "web", Orphan: true, State: "exited"},
		{Name: "worker", Orphan: true, State: "running"},
	}}
	got := compare(snap, cur)
	if len(got) != 1 || got[0].Subject != "service worker" {
		t.Errorf("changes = %v (stopped orphans must not be reported)", got)
	}
}

func TestPlanRestore(t *testing.T) {
	// Snapshot: db and cache running. Now: db running, cache stopped, and
	// a service "api" running that was not running then.
	snap := State{Project: "app", DaemonAvailable: true, Services: []Service{
		{Name: "api", Image: "app-api", Build: true},
		{Name: "cache", Image: "redis:7", State: "running"},
		{Name: "db", Image: "postgres:17", State: "running", Ports: []string{"127.0.0.1:5432->5432/tcp"}},
	}}
	data, _ := json.Marshal(snap)
	f := newFake()
	f.responses["compose ps"] = `{"ID":"aaa111","Name":"app-db-1","Service":"db","State":"running"}
{"ID":"ccc333","Name":"app-api-1","Service":"api","State":"running"}
`
	plan, err := NewWithRunner(f.run).PlanRestore(context.Background(), provider.Env{Root: t.TempDir()}, data)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range plan.Steps {
		got = append(got, s.Action+" "+s.Subject+" "+s.Target)
	}
	if strings.Join(got, ",") != "stop api ccc333,start cache " {
		t.Errorf("steps = %q", got)
	}
}

func TestPlanRestoreUnknownSnapshotState(t *testing.T) {
	data, _ := json.Marshal(State{DaemonAvailable: false})
	plan, err := NewWithRunner(newFake().run).PlanRestore(context.Background(), provider.Env{Root: t.TempDir()}, data)
	if err != nil || len(plan.Steps) != 0 || len(plan.Notes) != 1 {
		t.Errorf("plan=%+v err=%v", plan, err)
	}
}

func TestApplyNeverRunsDestructiveCommands(t *testing.T) {
	f := newFake()
	steps := []provider.Step{
		{Provider: Name, Action: ActionStop, Subject: "cache", Target: "bbb222"},
		{Provider: Name, Action: ActionStart, Subject: "db"},
	}
	NewWithRunner(f.run).Apply(context.Background(), provider.Env{Root: t.TempDir()}, steps)
	for _, call := range f.calls {
		joined := " " + strings.Join(call, " ") + " "
		for _, bad := range []string{" down ", " rm ", " -v ", "--volumes", "--remove-orphans", " prune "} {
			if strings.Contains(joined, bad) {
				t.Errorf("destructive docker command: %v", call)
			}
		}
		if call[0] == "compose" && call[1] == "up" && !strings.Contains(joined, "--pull never") {
			t.Errorf("up without --pull never: %v", call)
		}
	}
}

// TestRealDocker exercises the provider against a real daemon. It runs only
// when Docker is reachable and redis:7 is already present locally, so it
// never pulls images.
func TestRealDocker(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	if err := exec.Command("docker", "image", "inspect", "redis:7").Run(); err != nil {
		t.Skip("docker or redis:7 image not available")
	}
	ctx := context.Background()
	dir := t.TempDir()
	project := fmt.Sprintf("rewindtest%d", os.Getpid())
	compose := fmt.Sprintf(`name: %s
services:
  cache:
    image: redis:7
    environment:
      LEAK_CHECK: ${LEAK_CHECK_VALUE:-must-not-be-captured}
    healthcheck:
      test: ["CMD", "redis-cli", "ping"]
      interval: 1s
`, project)
	os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(compose), 0o644)
	t.Cleanup(func() {
		// Test-only cleanup of the throwaway project.
		exec.Command("docker", "compose", "--project-directory", dir, "down", "--volumes", "--timeout", "1").Run()
	})

	p := New()
	env := provider.Env{Root: dir}
	c, err := p.Capture(ctx, env)
	if err != nil {
		t.Fatal(err)
	}
	stopped := c.State
	if strings.Contains(string(stopped), "must-not-be-captured") {
		t.Fatal("secret leaked into captured state")
	}

	// Restore "running" state from a synthetic snapshot.
	st, _ := decodeState(stopped)
	st.Services[0].State = "running"
	running, _ := json.Marshal(st)
	plan, err := p.PlanRestore(ctx, env, running)
	if err != nil || len(plan.Steps) != 1 || plan.Steps[0].Action != ActionStart {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
	for _, r := range p.Apply(ctx, env, plan.Steps) {
		if r.Err != nil {
			t.Fatalf("start: %v", r.Err)
		}
	}

	// And back to the stopped snapshot.
	plan, err = p.PlanRestore(ctx, env, stopped)
	if err != nil || len(plan.Steps) != 1 || plan.Steps[0].Action != ActionStop {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
	for _, r := range p.Apply(ctx, env, plan.Steps) {
		if r.Err != nil {
			t.Fatalf("stop: %v", r.Err)
		}
	}
	changes, err := p.Diff(ctx, env, stopped)
	if err != nil || len(changes) != 0 {
		t.Errorf("diff after restore = %v, %v", changes, err)
	}
}
