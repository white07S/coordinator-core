package sweeps

import "strings"

// These are the rendered headings of .github/ISSUE_TEMPLATE/task.yml, including optional
// fields (GitHub renders their empty responses too). TestTaskSectionsMatchForm guards drift.
var taskSections = []string{"Goal", "Context", "Requirements", "Done when", "Not in scope", "Blocked by", "Type", "Size", "Who", "Prefers", "Model"}

// newerSections were added to the form after issues were written without them (Layer,
// Touches): their absence never makes an issue need the template.
var newerSections = []string{"Layer", "Touches"}

// This sweep checks section presence, not intake's content validation. A heading quoted in a
// fenced code sample does not count as a section of the issue.
func missingSections(body string) []string {
	present := map[string]bool{}
	var fence string
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if fence != "" {
			if strings.HasPrefix(line, fence) && strings.Trim(line, string(fence[0])+" \t") == "" {
				fence = ""
			}
			continue
		}
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			n := len(line) - len(strings.TrimLeft(line, string(line[0])))
			fence = line[:n]
			continue
		}
		if heading, ok := strings.CutPrefix(line, "### "); ok {
			present[strings.TrimSpace(heading)] = true
		}
	}
	var missing []string
	for _, section := range taskSections {
		if !present[section] {
			missing = append(missing, section)
		}
	}
	return missing
}
