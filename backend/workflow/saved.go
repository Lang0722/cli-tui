package workflow

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Scope says where a saved workflow lives.
type Scope string

const (
	// ScopeProject is Config.ProjectDir: shared through the repository.
	ScopeProject Scope = "project"
	// ScopeUser is Config.UserDir: the user's own, in every project.
	ScopeUser Scope = "user"
)

// Saved is a saved workflow: a script file named <meta.name>.js.
type Saved struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Scope       Scope    `json:"scope"`
	Path        string   `json:"path"`
	Phases      []string `json:"phases,omitempty"`
	// Error says why the file cannot run (it does not parse). Such a
	// file is listed under its file name so the user can find and fix it.
	Error string `json:"error,omitempty"`
}

// SetProjectDir changes the folder of project workflows, for a harness
// whose working directory can change.
func (e *Engine) SetProjectDir(dir string) {
	e.mu.Lock()
	e.projectDir = dir
	e.mu.Unlock()
}

func (e *Engine) savedDir(scope Scope) string {
	if scope == ScopeUser {
		return e.cfg.UserDir
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.projectDir
}

// scanSaved reads the workflow files of one folder.
func scanSaved(dir string, scope Scope) []Saved {
	if dir == "" {
		return nil
	}
	var out []Saved
	entries, _ := os.ReadDir(dir)
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".js") {
			continue
		}
		path := filepath.Join(dir, ent.Name())
		s := Saved{Name: strings.TrimSuffix(ent.Name(), ".js"), Scope: scope, Path: path}
		data, err := os.ReadFile(path)
		if err != nil {
			s.Error = err.Error()
		} else if script, err := Parse(string(data)); err != nil {
			s.Error = err.Error()
		} else {
			s.Name, s.Description = script.Meta.Name, script.Meta.Description
			for _, p := range script.Meta.Phases {
				s.Phases = append(s.Phases, p.Title)
			}
		}
		out = append(out, s)
	}
	return out
}

// Saved lists the saved workflows by name. A project workflow hides a
// user workflow of the same name.
func (e *Engine) Saved() []Saved {
	byName := map[string]Saved{}
	for _, scope := range []Scope{ScopeUser, ScopeProject} { // project last: it wins
		for _, s := range scanSaved(e.savedDir(scope), scope) {
			byName[s.Name] = s
		}
	}
	out := make([]Saved, 0, len(byName))
	for _, s := range byName {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Save writes a run's script to the folder of that scope as
// <meta.name>.js, replacing a workflow of the same name there.
func (e *Engine) Save(runID string, scope Scope) (Saved, error) {
	src, err := e.Script(runID)
	if err != nil {
		return Saved{}, err
	}
	return e.SaveScript(src, scope)
}

// SaveScript saves a script that is not tied to a run.
func (e *Engine) SaveScript(src string, scope Scope) (Saved, error) {
	if scope != ScopeProject && scope != ScopeUser {
		return Saved{}, fmt.Errorf("workflow: unknown scope %q", scope)
	}
	dir := e.savedDir(scope)
	if dir == "" {
		return Saved{}, fmt.Errorf("workflow: no folder is configured for %s workflows", scope)
	}
	script, err := Parse(src)
	if err != nil {
		return Saved{}, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return Saved{}, err
	}
	path := filepath.Join(dir, script.Meta.Name+".js")
	if err := writeFileAtomic(path, []byte(src)); err != nil {
		return Saved{}, err
	}
	s := Saved{Name: script.Meta.Name, Description: script.Meta.Description, Scope: scope, Path: path}
	for _, p := range script.Meta.Phases {
		s.Phases = append(s.Phases, p.Title)
	}
	return s, nil
}

// DeleteSaved removes a saved workflow from one scope.
func (e *Engine) DeleteSaved(name string, scope Scope) error {
	for _, s := range scanSaved(e.savedDir(scope), scope) {
		if s.Name == name {
			return os.Remove(s.Path)
		}
	}
	return fmt.Errorf("%w: %s", ErrNoSaved, name)
}

// loadSaved returns the source of the saved workflow of that name.
func (e *Engine) loadSaved(name string) (string, error) {
	for _, s := range e.Saved() {
		if s.Name != name {
			continue
		}
		if s.Error != "" {
			return "", fmt.Errorf("workflow: saved workflow %s cannot run: %s", name, s.Error)
		}
		data, err := os.ReadFile(s.Path)
		return string(data), err
	}
	return "", fmt.Errorf("%w: %s", ErrNoSaved, name)
}
