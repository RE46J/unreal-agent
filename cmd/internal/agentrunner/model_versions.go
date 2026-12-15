package agentrunner

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sync"

	"github.com/unreallabsai/unreal-agent/harness/modelcatalog"
)

// The model-versions.json switch (Job 4, DESIGN section 2): shared by the
// two catalog entrances so both read the same file. The file is Go
// field-name JSON, {"Version":1,"Models":"latest"|"all"}. A missing file or
// a missing Models is "latest". An unreadable file (broken JSON, Version
// other than 1, an unknown member, or Models outside the two values) also
// means "latest", is reported once to the Host log, and is never overwritten
// by a command (the display.json rule).
type modelVersionsFile struct {
	Version int
	Models  string
}

// ModelVersionsState is one read of model-versions.json.
type ModelVersionsState struct {
	Models  string // "latest" or "all" (the effective value)
	Path    string
	Problem string // "" when the file is absent or readable
}

// ModelVersionFilter reads the switch on every catalog it filters, so a
// change takes effect without a Host restart, and remembers the last
// catalog it handed out per provider (after filtering) for a later reader
// that must not read a fresh catalog (Job 4, DESIGN section 4-b).
type ModelVersionFilter struct {
	path string

	mu          sync.Mutex
	last        map[string]modelcatalog.Catalog
	lastProblem string
}

func NewModelVersionFilter(path string) *ModelVersionFilter {
	return &ModelVersionFilter{path: path, last: map[string]modelcatalog.Catalog{}}
}

func (f *ModelVersionFilter) Path() string {
	if f == nil {
		return ""
	}
	return f.path
}

// readState reads the file now. An unreadable file is logged once per
// distinct problem.
func (f *ModelVersionFilter) readState() ModelVersionsState {
	state := ModelVersionsState{Models: "latest", Path: f.path}
	if f.path == "" {
		return state
	}
	data, err := os.ReadFile(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return state
	}
	if err != nil {
		state.Problem = err.Error()
		f.noteProblem(state.Problem)
		return state
	}
	var file modelVersionsFile
	if err := json.Unmarshal(data, &file, json.RejectUnknownMembers(true)); err != nil {
		state.Problem = "invalid JSON: " + err.Error()
		f.noteProblem(state.Problem)
		return state
	}
	if file.Version != 1 {
		state.Problem = fmt.Sprintf("Version %d is not supported (want 1)", file.Version)
		f.noteProblem(state.Problem)
		return state
	}
	switch file.Models {
	case "", "latest":
		// The default.
	case "all":
		state.Models = "all"
	default:
		state.Problem = fmt.Sprintf("Models %q is not \"latest\" or \"all\"", file.Models)
		f.noteProblem(state.Problem)
		return state
	}
	f.noteProblem("")
	return state
}

func (f *ModelVersionFilter) noteProblem(problem string) {
	f.mu.Lock()
	changed := f.lastProblem != problem
	f.lastProblem = problem
	f.mu.Unlock()
	if changed && problem != "" {
		slog.Warn("model-versions.json unreadable; using latest", "path", f.path, "problem", problem)
	}
}

// State reports the current effective setting without filtering a catalog.
func (f *ModelVersionFilter) State() ModelVersionsState {
	if f == nil {
		return ModelVersionsState{Models: "latest"}
	}
	return f.readState()
}

// Set persists models ("latest" or "all") and returns the new state. An
// unreadable file is refused rather than overwritten.
func (f *ModelVersionFilter) Set(models string) (ModelVersionsState, error) {
	if models != "latest" && models != "all" {
		return ModelVersionsState{Models: "latest", Path: f.Path()}, fmt.Errorf("Models %q is not \"latest\" or \"all\"", models)
	}
	if f == nil || f.path == "" {
		return ModelVersionsState{Models: "latest"}, errors.New("model-versions.json path is not configured")
	}
	state := f.readState()
	if state.Problem != "" {
		return state, fmt.Errorf("model-versions.json が読めないので上書きしません: %s", state.Problem)
	}
	data, err := json.Marshal(modelVersionsFile{Version: 1, Models: models})
	if err != nil {
		return state, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(f.path), ".model-versions-*")
	if err != nil {
		return state, err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err = tmp.Write(data); err != nil {
		tmp.Close()
		return state, err
	}
	if err = tmp.Chmod(0600); err != nil {
		tmp.Close()
		return state, err
	}
	if err = tmp.Sync(); err != nil {
		tmp.Close()
		return state, err
	}
	if err = tmp.Close(); err != nil {
		return state, err
	}
	if err = os.Rename(name, f.path); err != nil {
		return state, err
	}
	return ModelVersionsState{Models: models, Path: f.path}, nil
}

// Apply filters one catalog by the setting read now and, when the catalog
// is available, remembers the filtered result for LastCatalog. An
// unavailable catalog is returned unchanged and never clears the remembered
// one.
func (f *ModelVersionFilter) Apply(provider string, c modelcatalog.Catalog) modelcatalog.Catalog {
	if f == nil {
		return modelcatalog.ApplyModelVersions(c, false)
	}
	all := f.readState().Models == "all"
	applied := modelcatalog.ApplyModelVersions(c, all)
	if applied.Available {
		f.mu.Lock()
		if f.last == nil {
			f.last = map[string]modelcatalog.Catalog{}
		}
		f.last[provider] = applied.Clone()
		f.mu.Unlock()
	}
	return applied
}

// LastCatalog returns the last catalog Apply handed out for provider, or
// false when none was remembered. It never reads a fresh catalog.
func (f *ModelVersionFilter) LastCatalog(provider string) (modelcatalog.Catalog, bool) {
	if f == nil {
		return modelcatalog.Catalog{}, false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.last[provider]
	if !ok {
		return modelcatalog.Catalog{}, false
	}
	return c.Clone(), true
}
