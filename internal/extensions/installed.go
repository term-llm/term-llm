package extensions

import "os"

// InstalledSummary is an install record as Settings shows it.
type InstalledSummary struct {
	Source         string `json:"source"`
	Commit         string `json:"commit"`
	HasJS          bool   `json:"has_js"`
	Official       bool   `json:"official"`
	PreviousCommit string `json:"previous_commit,omitempty"`
}

// summarizeLock reads the install records under root for the snapshot.
func summarizeLock(root *os.Root) (map[string]InstalledSummary, error) {
	lock, err := readLock(root)
	if err != nil {
		return map[string]InstalledSummary{}, err
	}
	out := make(map[string]InstalledSummary, len(lock))
	for id, entry := range lock {
		info := InstalledSummary{Source: entry.Source.String(), Commit: entry.Commit, HasJS: entry.HasJS, Official: entry.Source.Official()}
		if entry.Previous != nil {
			info.PreviousCommit = entry.Previous.Commit
		}
		out[id] = info
	}
	return out, nil
}
