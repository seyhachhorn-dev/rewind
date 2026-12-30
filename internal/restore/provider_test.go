package restore

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/seyhachhorn-dev/rewind/internal/provider"
)

// fakeProvider records a "running" flag and checks that, when Apply runs,
// the workspace file it depends on has already been restored.
type fakeProvider struct {
	running     bool
	captureErr  error
	applied     []provider.Step
	fileAtApply string
}

func (f *fakeProvider) Name() string { return "fake" }
func (f *fakeProvider) Detect(context.Context, provider.Env) (bool, error) {
	return true, nil
}
func (f *fakeProvider) Capture(context.Context, provider.Env) (provider.Captured, error) {
	if f.captureErr != nil {
		return provider.Captured{}, f.captureErr
	}
	data, err := json.Marshal(map[string]bool{"running": f.running})
	return provider.Captured{State: data}, err
}
func (f *fakeProvider) Describe(json.RawMessage) ([]string, error) { return nil, nil }
func (f *fakeProvider) Diff(context.Context, provider.Env, json.RawMessage) ([]provider.Change, error) {
	return nil, nil
}
func (f *fakeProvider) PlanRestore(_ context.Context, _ provider.Env, data json.RawMessage) (provider.Plan, error) {
	var st map[string]bool
	json.Unmarshal(data, &st)
	if st["running"] == f.running {
		return provider.Plan{}, nil
	}
	action := "stop"
	if st["running"] {
		action = "start"
	}
	return provider.Plan{Steps: []provider.Step{{Provider: "fake", Action: action, Subject: "svc"}}}, nil
}
func (f *fakeProvider) Apply(_ context.Context, env provider.Env, steps []provider.Step) []provider.Result {
	b, _ := os.ReadFile(filepath.Join(env.Root, "compose.yaml"))
	f.fileAtApply = string(b)
	f.applied = append(f.applied, steps...)
	var out []provider.Result
	for _, s := range steps {
		f.running = s.Action == "start"
		out = append(out, provider.Result{Step: s})
	}
	return out
}

func TestProviderStateIsCapturedAndRestored(t *testing.T) {
	f := setup(t)
	fp := &fakeProvider{running: true}
	f.snap.Providers = []provider.Provider{fp}
	f.write("compose.yaml", "v1")
	s := f.save("s")
	m, _ := f.snap.Load(s)
	if string(m.Providers["fake"]) != `{"running":true}` {
		t.Fatalf("providers = %s", m.Providers)
	}

	fp.running = false
	f.write("compose.yaml", "v2")

	// Without --services: planned and shown, not applied.
	p := f.plan(s, Options{})
	if len(p.Services) != 1 || len(p.AppliedServices()) != 0 {
		t.Fatalf("services=%v applied=%v", p.Services, p.AppliedServices())
	}
	f.restore(s, Options{})
	if len(fp.applied) != 0 || fp.running {
		t.Error("service steps applied without --services")
	}

	// With --services: applied after the compose file is restored.
	f.write("compose.yaml", "v2")
	res := f.restore(s, Options{Providers: []string{"fake"}})
	if len(res.Services) != 1 || res.Services[0].Err != nil || !fp.running {
		t.Fatalf("services result = %+v", res.Services)
	}
	if fp.fileAtApply != "v1" {
		t.Errorf("provider ran before files were restored (saw %q)", fp.fileAtApply)
	}
}

func TestServicesOnlyRestore(t *testing.T) {
	f := setup(t)
	fp := &fakeProvider{running: true}
	f.snap.Providers = []provider.Provider{fp}
	f.write("a", "x")
	s := f.save("s")
	fp.running = false

	p := f.plan(s, Options{Providers: []string{"fake"}})
	if len(p.Actions) != 0 || !p.HasChanges() {
		t.Fatalf("actions=%v hasChanges=%v", p.Actions, p.HasChanges())
	}
	res := f.restore(s, Options{Providers: []string{"fake"}})
	if !fp.running || res.Recovery == nil {
		t.Errorf("running=%v recovery=%v", fp.running, res.Recovery)
	}
}

func TestProviderFailureDoesNotFailSave(t *testing.T) {
	f := setup(t)
	f.snap.Providers = []provider.Provider{&fakeProvider{captureErr: errors.New("daemon exploded")}}
	f.write("a", "x")
	res, err := f.snap.Save(context.Background(), f.ws, f.cfg, "s")
	if err != nil {
		t.Fatal(err)
	}
	if res.Snapshot.Status != "complete" || len(res.Manifest.Warnings) != 1 || res.Manifest.Providers != nil {
		t.Errorf("status=%s warnings=%v providers=%v", res.Snapshot.Status, res.Manifest.Warnings, res.Manifest.Providers)
	}
}

// blobProvider stores its state as a blob, like the Postgres provider's
// dumps, and can be told to fail capture (e.g. the database is down).
type blobProvider struct {
	content    string
	failNow    bool
	applyCount int
}

func (b *blobProvider) Name() string                                       { return "pg" }
func (b *blobProvider) Detect(context.Context, provider.Env) (bool, error) { return true, nil }
func (b *blobProvider) Capture(_ context.Context, env provider.Env) (provider.Captured, error) {
	if b.failNow {
		return provider.Captured{Warnings: []string{"app: not captured: connection refused"}, State: []byte(`{}`)}, nil
	}
	ref, err := env.Blobs.Put(strings.NewReader(b.content))
	if err != nil {
		return provider.Captured{}, err
	}
	state, _ := json.Marshal(map[string]string{"dump": ref.Hash})
	return provider.Captured{State: state, Blobs: []string{ref.Hash}}, nil
}
func (b *blobProvider) Describe(json.RawMessage) ([]string, error) { return nil, nil }
func (b *blobProvider) Diff(context.Context, provider.Env, json.RawMessage) ([]provider.Change, error) {
	return nil, nil
}
func (b *blobProvider) PlanRestore(_ context.Context, _ provider.Env, data json.RawMessage) (provider.Plan, error) {
	return provider.Plan{Steps: []provider.Step{{Provider: "pg", Action: "restore", Subject: "app"}}}, nil
}
func (b *blobProvider) Apply(_ context.Context, _ provider.Env, steps []provider.Step) []provider.Result {
	b.applyCount++
	return []provider.Result{{Step: steps[0]}}
}

func TestCorruptProviderBlobAbortsRestore(t *testing.T) {
	f := setup(t)
	bp := &blobProvider{content: "unique dump content"}
	f.snap.Providers = []provider.Provider{bp}
	f.write("a", "v1")
	s := f.save("s")
	f.write("a", "v2")

	m, _ := f.snap.Load(s)
	h := m.ProviderBlobs["pg"][0]
	p := filepath.Join(f.data, "blobs", h[:2], h)
	os.Chmod(p, 0o600)
	os.WriteFile(p, []byte("rotten"), 0o600)

	_, err := f.engine.Apply(context.Background(), f.ws, f.cfg, f.plan(s, Options{Providers: []string{"pg"}}))
	if !errors.Is(err, ErrIntegrity) || bp.applyCount != 0 || f.read("a") != "v2" {
		t.Errorf("err=%v applyCount=%d a=%q", err, bp.applyCount, f.read("a"))
	}
}

func TestProviderRestoreRefusedWithoutRecoveryCapture(t *testing.T) {
	f := setup(t)
	bp := &blobProvider{content: "dump"}
	f.snap.Providers = []provider.Provider{bp}
	f.write("a", "v1")
	s := f.save("s")

	// The database is unreachable now, so the recovery snapshot cannot
	// back it up; replacing it would be irreversible.
	bp.failNow = true
	_, err := f.engine.Apply(context.Background(), f.ws, f.cfg, f.plan(s, Options{Providers: []string{"pg"}}))
	if !errors.Is(err, ErrRecoveryIncomplete) || bp.applyCount != 0 {
		t.Errorf("err=%v applyCount=%d", err, bp.applyCount)
	}
}
