package extensions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"sort"
)

// checkOfficial sets p.Official for a source in the term-llm organization
// only when the commit is on that repository's default branch. GitHub serves
// commits from every fork in the network through the parent repository, so
// anyone could otherwise publish code that looks official by opening a pull
// request and installing its commit. Any doubt counts as not official.
func (in *Installer) checkOfficial(ctx context.Context, p *Plan) {
	if !p.Source.InOfficialOrg() {
		return
	}
	repo := p.Source.Owner + "/" + p.Source.Repo
	ok, err := in.Fetcher.OnDefaultBranch(ctx, p.Source, p.Commit)
	switch {
	case err != nil:
		p.OfficialUnverified = fmt.Sprintf("could not confirm the commit is on %s's default branch: %v", repo, err)
	case !ok:
		p.OfficialUnverified = fmt.Sprintf("the commit is not on %s's default branch, so it may come from a fork", repo)
	default:
		p.Official = true
	}
}

// readCurrent compares an update with the installed copy. Hold the directory
// lock: it checks the install record is still the one planned against and
// reads the files that record describes.
func readCurrent(root *os.Root, p *Plan) error {
	lock, err := readLock(root)
	if err != nil {
		return err
	}
	if !sameInstall(lock[p.ID], p.Current) {
		return fmt.Errorf("%s changed while this was planned; run the command again", p.ID)
	}
	installed, dropped, err := readInstalled(root, p.ID)
	if err != nil {
		return err
	}
	p.installedState = installedState(installed)
	p.Changes = diffFiles(installed, p.files)
	p.Changes.Dropped = dropped
	findLocalEdits(root, p, installed)
	// Keep the old text of changed files so an update can be reviewed as a diff.
	p.previous, err = readInstalledFiles(root, p.ID, p.Changes.Changed)
	return err
}

// installedState fingerprints installed file hashes.
func installedState(installed map[string][sha256.Size]byte) string {
	h := sha256.New()
	for _, name := range sortedHashKeys(installed) {
		sum := installed[name]
		fmt.Fprintf(h, "%s\x00", name)
		h.Write(sum[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}

func sortedHashKeys(m map[string][sha256.Size]byte) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// findLocalEdits records the installed files that were changed, added or
// deleted since install and whose state the update would replace. A file whose
// installed text already matches the update is not reported: nothing would be
// lost.
func findLocalEdits(root *os.Root, p *Plan, installed map[string][sha256.Size]byte) {
	names := sortedHashKeys(installed)
	recorded := p.Current.Files
	if recorded == nil {
		// Recorded before per-file hashes: the content hash can only say
		// whether anything changed.
		contents, err := readInstalledFiles(root, p.ID, names)
		p.Changes.EditedUnknown = err != nil || ContentHash(contents) != p.Current.ContentHash
		return
	}
	var edited []string
	for _, name := range names {
		sum := installed[name]
		if recorded[name] == hex.EncodeToString(sum[:]) {
			continue
		}
		if next, ok := p.files[name]; ok && sha256.Sum256(next) == sum {
			continue
		}
		edited = append(edited, name)
	}
	// Shipping a file again undoes its local deletion.
	for name := range recorded {
		if _, ok := installed[name]; !ok && p.files[name] != nil {
			edited = append(edited, name)
		}
	}
	sort.Strings(edited)
	p.Changes.Edited = edited
}
