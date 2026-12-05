// Package board holds the ids of the board the coordinator writes to: the project, its
// single-select fields and their options. They come from configuration, never from code.
package board

import (
	"fmt"
)

// IDs are the board's node ids.
type IDs struct {
	Login     string `json:"login"`      // the board's owner, e.g. acme
	Number    int    `json:"number"`     // the board's number, e.g. 7
	ProjectID string `json:"project_id"` // its node id, PVT_…
	Status    Field  `json:"status"`
	Size      Field  `json:"size"`
	Project   Field  `json:"project"`
	// ProjectName is the value of the Project field (e.g. "Coordinator") for a repository
	// Projects does not name.
	ProjectName string `json:"project_name"`
	// Projects is each repository's value of the Project field (owner/repo -> "Shop"), from
	// the repositories file; not in the JSON.
	Projects map[string]string `json:"-"`
}

// ProjectOf is the Project value for an issue of repo.
func (ids IDs) ProjectOf(repo string) string {
	if p := ids.Projects[repo]; p != "" {
		return p
	}
	return ids.ProjectName
}

// Field is a single-select field: its node id and its options, name → option id.
type Field struct {
	ID      string            `json:"id"`
	Options map[string]string `json:"options"`
}

// Option returns the id of the option called name.
func (f Field) Option(name string) (string, error) {
	id, ok := f.Options[name]
	if !ok {
		return "", fmt.Errorf("board: field %s has no option %q", f.ID, name)
	}
	return id, nil
}
