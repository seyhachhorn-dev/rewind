package restore

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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
func (f *fakeProvider) Capture(context.Context, provider.Env) (json.RawMessage, []string, error) {
	if f.captureErr != nil {
		return nil, nil, f.captureErr
	}
	data, err := json.Marshal(map[string]bool{"running": f.running})
	return data, nil, err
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
	if len(p.Services) != 1 || p.ApplyServices {
		t.Fatalf("services=%v apply=%v", p.Services, p.ApplyServices)
	}
	f.restore(s, Options{})
	if len(fp.applied) != 0 || fp.running {
		t.Error("service steps applied without --services")
	}

	// With --services: applied after the compose file is restored.
	f.write("compose.yaml", "v2")
	res := f.restore(s, Options{Services: true})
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

	p := f.plan(s, Options{Services: true})
	if len(p.Actions) != 0 || !p.HasChanges() {
		t.Fatalf("actions=%v hasChanges=%v", p.Actions, p.HasChanges())
	}
	res := f.restore(s, Options{Services: true})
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
