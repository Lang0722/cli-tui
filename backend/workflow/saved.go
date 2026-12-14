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

// savedDir is the folder of a scope. projectDir is the caller's folder of
// project workflows, "" for the configured one.
func (e *Engine) savedDir(scope Scope, projectDir string) string {
	if scope == ScopeUser {
		return e.cfg.UserDir
	}
	if projectDir != "" {
		return projectDir
	}
	return e.cfg.ProjectDir
}

func (e *Engine) reserved(name string) bool {
	for _, r := range e.cfg.Reserved {
		if r == name {
			return true
		}
	}
	return false
}

// scanSaved reads the workflow files of one folder: one entry per name.
// A workflow is known by its meta.name, a file that does not parse by its
// file name. When several files claim a name, one that parses wins over
// one that does not, then <name>.js over a file named otherwise (a copy
// whose meta was not renamed), then the first by file name.
func (e *Engine) scanSaved(dir string, scope Scope) []Saved {
	if dir == "" {
		return nil
	}
	byName := map[string]Saved{}
	entries, _ := os.ReadDir(dir) // sorted by file name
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
			if e.reserved(s.Name) {
				s.Error = "/" + s.Name + " is a command of the app: give the workflow another meta.name"
			}
		}
		if old, taken := byName[s.Name]; !taken || better(s, old) {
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

// better reports whether s should stand for their shared name instead of
// old, which was found first.
func better(s, old Saved) bool {
	if (s.Error == "") != (old.Error == "") {
		return s.Error == ""
	}
	own := func(v Saved) bool { return filepath.Base(v.Path) == v.Name+".js" }
	return own(s) && !own(old)
}

// Saved lists the saved workflows by name: the user's and those of
// projectDir ("": Config.ProjectDir). A project workflow hides a user
// workflow of the same name, unless only the user's can run.
func (e *Engine) Saved(projectDir string) []Saved {
	byName := map[string]Saved{}
	for _, s := range e.scanSaved(e.savedDir(ScopeUser, ""), ScopeUser) {
		byName[s.Name] = s
	}
	for _, s := range e.scanSaved(e.savedDir(ScopeProject, projectDir), ScopeProject) {
		if old, taken := byName[s.Name]; taken && s.Error != "" && old.Error == "" {
			continue
		}
		byName[s.Name] = s
	}
	out := make([]Saved, 0, len(byName))
	for _, s := range byName {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Save writes a run's script to the folder of that scope as
// <meta.name>.js, replacing a workflow of the same name there. For
// ScopeProject, projectDir is the folder ("": Config.ProjectDir).
func (e *Engine) Save(runID string, scope Scope, projectDir string) (Saved, error) {
	src, err := e.Script(runID)
	if err != nil {
		return Saved{}, err
	}
	return e.SaveScript(src, scope, projectDir)
}

// SaveScript saves a script that is not tied to a run.
func (e *Engine) SaveScript(src string, scope Scope, projectDir string) (Saved, error) {
	if scope != ScopeProject && scope != ScopeUser {
		return Saved{}, fmt.Errorf("workflow: unknown scope %q", scope)
	}
	dir := e.savedDir(scope, projectDir)
	if dir == "" {
		return Saved{}, fmt.Errorf("workflow: no folder is configured for %s workflows", scope)
	}
	script, err := Parse(src)
	if err != nil {
		return Saved{}, err
	}
	if e.reserved(script.Meta.Name) {
		return Saved{}, fmt.Errorf("workflow: /%s is already a command of the app: change meta.name to save this workflow", script.Meta.Name)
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
func (e *Engine) DeleteSaved(name string, scope Scope, projectDir string) error {
	for _, s := range e.scanSaved(e.savedDir(scope, projectDir), scope) {
		if s.Name == name {
			return os.Remove(s.Path)
		}
	}
	return fmt.Errorf("%w: %s", ErrNoSaved, name)
}

// loadSaved returns the source of the saved workflow of that name.
func (e *Engine) loadSaved(name, projectDir string) (string, error) {
	for _, s := range e.Saved(projectDir) {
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
