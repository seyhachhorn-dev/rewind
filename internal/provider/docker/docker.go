// Package docker captures and restores Docker Compose service state using
// the `docker compose` CLI.
//
// Captured: the project name and, per service, image reference, build flag,
// published ports, healthcheck presence, and, if the daemon is reachable,
// container state, health, and image ID. Environment variables are never
// decoded: `docker compose config` interpolates secrets from .env into its
// output, so only an allow-list of fields is read.
//
// Restore only ever runs `docker compose up -d --pull never` and
// `docker stop`. It never runs down, rm, or --remove-orphans and never
// touches volumes, so service data is not affected.
package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/seyhachhorn-dev/rewind/internal/provider"
)

// Name is the provider's manifest key.
const Name = "docker"

// composeFiles are the default file names `docker compose` looks for.
var composeFiles = []string{"compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml"}

// State is the captured Compose state.
type State struct {
	Project string `json:"project"`
	// DaemonAvailable is false if the Docker daemon could not be reached
	// at capture time; runtime fields are then empty and unknown.
	DaemonAvailable bool      `json:"daemon_available"`
	DaemonError     string    `json:"daemon_error,omitempty"`
	Services        []Service `json:"services"`
}

// Service is one Compose service.
type Service struct {
	Name        string   `json:"name"`
	Image       string   `json:"image,omitempty"`
	Build       bool     `json:"build,omitempty"`
	Ports       []string `json:"ports,omitempty"`
	Healthcheck bool     `json:"healthcheck,omitempty"`
	// Orphan marks a container whose service is not in the compose file.
	Orphan bool `json:"orphan,omitempty"`

	ContainerID string `json:"container_id,omitempty"`
	State       string `json:"state,omitempty"` // container state, "" if no container
	Health      string `json:"health,omitempty"`
	ImageID     string `json:"image_id,omitempty"`
}

// Running reports whether the service's container is running.
func (s Service) Running() bool { return s.State == "running" }

// Runner executes a docker CLI command in dir. Tests replace it.
type Runner func(ctx context.Context, dir string, args ...string) ([]byte, error)

// Provider is the Docker Compose provider.
type Provider struct {
	run Runner
}

// New returns a provider that runs the real docker CLI.
func New() *Provider { return &Provider{run: execRunner} }

// NewWithRunner returns a provider using a custom runner (for tests).
func NewWithRunner(r Runner) *Provider { return &Provider{run: r} }

func execRunner(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("docker %s: %s", strings.Join(args[:min(2, len(args))], " "), msg)
	}
	return stdout.Bytes(), nil
}

// Name implements provider.Provider.
func (p *Provider) Name() string { return Name }

// Detect reports whether the workspace root has a Compose file.
func (p *Provider) Detect(_ context.Context, env provider.Env) (bool, error) {
	for _, name := range composeFiles {
		fi, err := os.Lstat(filepath.Join(env.Root, name))
		if err == nil && fi.Mode().IsRegular() {
			return true, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

// composeConfig is the allow-listed subset of `docker compose config`.
// Do not add "environment", "env_file" contents, "secrets", or "configs":
// the output is interpolated and would contain secret values.
type composeConfig struct {
	Name     string `json:"name"`
	Services map[string]struct {
		Image       string          `json:"image"`
		Build       json.RawMessage `json:"build"`
		Healthcheck json.RawMessage `json:"healthcheck"`
		Ports       []struct {
			HostIP    string `json:"host_ip"`
			Target    int    `json:"target"`
			Published string `json:"published"`
			Protocol  string `json:"protocol"`
		} `json:"ports"`
	} `json:"services"`
}

type psEntry struct {
	ID      string `json:"ID"`
	Name    string `json:"Name"`
	Service string `json:"Service"`
	State   string `json:"State"`
	Health  string `json:"Health"`
}

type imageEntry struct {
	ID            string `json:"ID"`
	ContainerName string `json:"ContainerName"`
}

// Capture implements provider.Provider.
func (p *Provider) Capture(ctx context.Context, env provider.Env) (provider.Captured, error) {
	st, warnings, err := p.current(ctx, env)
	if err != nil {
		return provider.Captured{Warnings: warnings}, err
	}
	data, err := json.Marshal(st)
	return provider.Captured{State: data, Warnings: warnings}, err
}

func (p *Provider) current(ctx context.Context, env provider.Env) (*State, []string, error) {
	out, err := p.run(ctx, env.Root, "compose", "config", "--format", "json")
	if err != nil {
		return nil, nil, err
	}
	var cfg composeConfig
	if err := json.Unmarshal(out, &cfg); err != nil {
		return nil, nil, fmt.Errorf("parse docker compose config: %w", err)
	}
	st := &State{Project: cfg.Name}
	for name, svc := range cfg.Services {
		s := Service{
			Name:        name,
			Image:       svc.Image,
			Build:       len(svc.Build) > 0 && string(svc.Build) != "null",
			Healthcheck: len(svc.Healthcheck) > 0 && string(svc.Healthcheck) != "null",
		}
		for _, pt := range svc.Ports {
			s.Ports = append(s.Ports, formatPort(pt.HostIP, pt.Published, pt.Target, pt.Protocol))
		}
		slices.Sort(s.Ports)
		st.Services = append(st.Services, s)
	}
	// Index by position, not pointer: appending orphans below may move the
	// slice to a new array, which would leave pointers dangling.
	byName := map[string]int{}
	for i := range st.Services {
		byName[st.Services[i].Name] = i
	}

	var warnings []string
	out, err = p.run(ctx, env.Root, "compose", "ps", "--all", "--format", "json")
	if err != nil {
		// The compose file is still captured; runtime state is unknown.
		st.DaemonError = err.Error()
		sortServices(st)
		return st, []string{"Docker daemon not reachable; service state not recorded: " + err.Error()}, nil
	}
	st.DaemonAvailable = true
	entries, err := decodeLines[psEntry](out)
	if err != nil {
		return nil, nil, fmt.Errorf("parse docker compose ps: %w", err)
	}

	imageIDs := map[string]string{}
	if out, err := p.run(ctx, env.Root, "compose", "images", "--format", "json"); err != nil {
		warnings = append(warnings, "could not read image IDs: "+err.Error())
	} else if imgs, err := decodeLines[imageEntry](out); err != nil {
		warnings = append(warnings, "could not parse image IDs: "+err.Error())
	} else {
		for _, img := range imgs {
			imageIDs[img.ContainerName] = img.ID
		}
	}

	for _, e := range entries {
		i, ok := byName[e.Service]
		if !ok {
			st.Services = append(st.Services, Service{Name: e.Service, Orphan: true})
			i = len(st.Services) - 1
			byName[e.Service] = i
		}
		s := &st.Services[i]
		if s.ContainerID != "" {
			continue // scaled service: record the first container
		}
		s.ContainerID, s.State, s.Health, s.ImageID = e.ID, e.State, e.Health, imageIDs[e.Name]
	}
	sortServices(st)
	return st, warnings, nil
}

func sortServices(st *State) {
	slices.SortFunc(st.Services, func(a, b Service) int { return strings.Compare(a.Name, b.Name) })
}

func formatPort(hostIP, published string, target int, proto string) string {
	s := fmt.Sprintf("%d/%s", target, proto)
	if published != "" {
		s = published + "->" + s
		if hostIP != "" {
			s = hostIP + ":" + s
		}
	}
	return s
}

// decodeLines accepts either a JSON array or one JSON object per line;
// `docker compose` uses both depending on the subcommand and version.
func decodeLines[T any](data []byte) ([]T, error) {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil, nil
	}
	if data[0] == '[' {
		var out []T
		err := json.Unmarshal(data, &out)
		return out, err
	}
	var out []T
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var v T
		if err := json.Unmarshal(line, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, sc.Err()
}

func decodeState(data json.RawMessage) (*State, error) {
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("decode docker state: %w", err)
	}
	return &st, nil
}

// Describe implements provider.Provider.
func (p *Provider) Describe(data json.RawMessage) ([]string, error) {
	st, err := decodeState(data)
	if err != nil {
		return nil, err
	}
	lines := []string{fmt.Sprintf("Compose project %q", st.Project)}
	if !st.DaemonAvailable {
		lines = append(lines, "service state unknown (Docker daemon was not reachable)")
	}
	for _, s := range st.Services {
		lines = append(lines, describeService(s, st.DaemonAvailable))
	}
	return lines, nil
}

func describeService(s Service, runtime bool) string {
	var parts []string
	if runtime {
		state := s.State
		if state == "" {
			state = "not created"
		}
		if s.Health != "" {
			state += ", " + s.Health
		}
		parts = append(parts, state)
	}
	switch {
	case s.Image != "":
		img := s.Image
		if s.ImageID != "" {
			img += " " + shortID(s.ImageID)
		}
		parts = append(parts, img)
	case s.Build:
		parts = append(parts, "built locally")
	}
	if len(s.Ports) > 0 {
		parts = append(parts, strings.Join(s.Ports, ", "))
	}
	if s.Orphan {
		parts = append(parts, "not in compose file")
	}
	return fmt.Sprintf("%s: %s", s.Name, strings.Join(parts, "; "))
}

func shortID(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		id = id[:12]
	}
	return id
}

// Diff implements provider.Provider.
func (p *Provider) Diff(ctx context.Context, env provider.Env, data json.RawMessage) ([]provider.Change, error) {
	snap, err := decodeState(data)
	if err != nil {
		return nil, err
	}
	cur, _, err := p.current(ctx, env)
	if err != nil {
		return nil, err
	}
	return compare(snap, cur), nil
}

func compare(snap, cur *State) []provider.Change {
	var out []provider.Change
	add := func(svc, format string, args ...any) {
		out = append(out, provider.Change{Subject: "service " + svc, Detail: fmt.Sprintf(format, args...)})
	}
	runtime := snap.DaemonAvailable && cur.DaemonAvailable
	curBy := index(cur)
	snapBy := index(snap)

	for _, s := range snap.Services {
		c, ok := curBy[s.Name]
		if !ok {
			if !s.Orphan {
				add(s.Name, "removed from the compose file")
			}
			continue
		}
		if !s.Orphan && c.Orphan {
			add(s.Name, "removed from the compose file (container still exists)")
		}
		if s.Image != c.Image {
			add(s.Name, "image %s → %s", orNone(s.Image), orNone(c.Image))
		} else if runtime && s.ImageID != "" && c.ImageID != "" && s.ImageID != c.ImageID {
			add(s.Name, "image %s is now a different build (%s → %s)", s.Image, shortID(s.ImageID), shortID(c.ImageID))
		}
		if !slices.Equal(s.Ports, c.Ports) {
			add(s.Name, "ports [%s] → [%s]", strings.Join(s.Ports, ", "), strings.Join(c.Ports, ", "))
		}
		if runtime && s.Running() != c.Running() {
			add(s.Name, "%s → %s", runState(s), runState(c))
		}
	}
	for _, c := range cur.Services {
		if _, ok := snapBy[c.Name]; ok {
			continue
		}
		if c.Orphan {
			// A stopped leftover container (e.g. after restore removed the
			// service from the compose file) does not affect the workspace;
			// rewind never deletes containers, so do not report it forever.
			if c.Running() {
				add(c.Name, "running, but the service is not in the compose file")
			}
		} else {
			add(c.Name, "added to the compose file")
		}
	}
	slices.SortStableFunc(out, func(a, b provider.Change) int { return strings.Compare(a.Subject, b.Subject) })
	return out
}

func index(st *State) map[string]Service {
	m := make(map[string]Service, len(st.Services))
	for _, s := range st.Services {
		m[s.Name] = s
	}
	return m
}

func runState(s Service) string {
	if s.Running() {
		return "running"
	}
	return "stopped"
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

// Step actions.
const (
	ActionStart    = "start"
	ActionRecreate = "recreate"
	ActionStop     = "stop"
)

// PlanRestore implements provider.Restorer. Services running in the
// snapshot are started (or recreated if their configuration differs);
// services running now that were not running in the snapshot are stopped.
func (p *Provider) PlanRestore(ctx context.Context, env provider.Env, data json.RawMessage) (provider.Plan, error) {
	var plan provider.Plan
	snap, err := decodeState(data)
	if err != nil {
		return plan, err
	}
	if !snap.DaemonAvailable {
		plan.Notes = append(plan.Notes, "service state was not recorded in this snapshot (Docker was not reachable); services are left as they are")
		return plan, nil
	}
	cur, _, err := p.current(ctx, env)
	if err != nil {
		return plan, err
	}
	if !cur.DaemonAvailable {
		return plan, fmt.Errorf("docker daemon not reachable: %s", cur.DaemonError)
	}
	curBy := index(cur)
	snapBy := index(snap)

	for _, c := range cur.Services {
		s, inSnap := snapBy[c.Name]
		if c.Running() && (!inSnap || !s.Running()) {
			plan.Steps = append(plan.Steps, provider.Step{
				Provider: Name, Action: ActionStop, Subject: c.Name, Target: c.ContainerID,
				Detail: "not running in the snapshot",
			})
		}
	}
	for _, s := range snap.Services {
		if !s.Running() || s.Orphan {
			continue
		}
		c, ok := curBy[s.Name]
		switch {
		case !ok || !c.Running():
			plan.Steps = append(plan.Steps, provider.Step{Provider: Name, Action: ActionStart, Subject: s.Name, Detail: "running in the snapshot"})
		case c.Image != s.Image || !slices.Equal(c.Ports, s.Ports):
			plan.Steps = append(plan.Steps, provider.Step{Provider: Name, Action: ActionRecreate, Subject: s.Name, Detail: "configuration differs from the snapshot"})
		}
		if ok && s.ImageID != "" && c.ImageID != "" && s.ImageID != c.ImageID && c.Image == s.Image {
			plan.Notes = append(plan.Notes, fmt.Sprintf("%s: image %s was build %s in the snapshot and is %s now; images are not rolled back",
				s.Name, s.Image, shortID(s.ImageID), shortID(c.ImageID)))
		}
		if s.Build {
			plan.Notes = append(plan.Notes, fmt.Sprintf("%s is built locally; starting it may run a build", s.Name))
		}
	}
	return plan, nil
}

// Apply implements provider.Restorer. Stops run before starts so freed
// ports are available. Results are verified against a fresh capture.
func (p *Provider) Apply(ctx context.Context, env provider.Env, steps []provider.Step) []provider.Result {
	results := make([]provider.Result, len(steps))
	var stopIDs, upServices []string
	for i, s := range steps {
		results[i].Step = s
		switch s.Action {
		case ActionStop:
			stopIDs = append(stopIDs, s.Target)
		case ActionStart, ActionRecreate:
			upServices = append(upServices, s.Subject)
		default:
			results[i].Err = fmt.Errorf("unknown docker action %q", s.Action)
		}
	}

	var stopErr, upErr error
	if len(stopIDs) > 0 {
		_, stopErr = p.run(ctx, env.Root, append([]string{"stop"}, stopIDs...)...)
	}
	if len(upServices) > 0 {
		args := []string{"compose", "up", "--detach", "--pull", "never", "--wait", "--wait-timeout", "120"}
		_, upErr = p.run(ctx, env.Root, append(args, upServices...)...)
	}

	cur, _, err := p.current(ctx, env)
	for i := range results {
		r := &results[i]
		if r.Err != nil {
			continue
		}
		if err != nil {
			r.Err = fmt.Errorf("could not verify: %w", err)
			continue
		}
		svc, found := index(cur)[r.Step.Subject]
		switch r.Step.Action {
		case ActionStop:
			if found && svc.Running() {
				r.Err = errors.Join(errors.New("still running"), stopErr)
			}
		default:
			switch {
			case !found || !svc.Running():
				r.Err = errors.Join(errors.New("not running"), upErr)
			case svc.Health != "" && svc.Health != "healthy":
				r.Err = errors.Join(fmt.Errorf("running but %s", svc.Health), upErr)
			}
		}
	}
	return results
}
