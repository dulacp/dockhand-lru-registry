/*
Copyright © 2021 BoxBoat

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package proxy

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"

	"github.com/boxboat/dockhand-lru-registry/pkg/common"
)

// repositoriesSubPath is the location, under the registry root directory, where
// the distribution registry stores per-repository metadata (tag, manifest and
// layer "link" files). The blob store lives elsewhere and is never touched here.
const repositoriesSubPath = "docker/registry/v2/repositories"

// maxLinkSize caps how many bytes we read when validating a link file. A correct
// link holds a single "<algorithm>:<hex>" digest — at most 135 bytes (sha512).
// Anything larger is corrupt by definition, and the cap stops us slurping an
// unexpectedly large file.
const maxLinkSize = 256

// validLinkContent matches a well-formed content-addressable link file: an
// "<algorithm>:<hex>" digest exactly as the registry writes it (e.g.
// sha256:<64 hex>). Empty, truncated, or garbage link files — left behind when a
// push is interrupted, typically by a full disk — fail this and are corrupt.
var validLinkContent = regexp.MustCompile(`^[a-z0-9]+:[0-9a-f]{32,}$`)

// findCorruptObjects scans a registry repositories tree and returns the set of
// filesystem paths that would abort `registry garbage-collect`'s mark phase and
// must be removed before GC can complete:
//
//   - A repository directory that has uploaded layers (_layers) but no
//     _manifests/tags directory at all. The registry still enumerates it as a
//     repository, but Tags() then returns ErrRepositoryUnknown ("unknown
//     repository"), aborting the mark. This is the on-disk shape of a push
//     interrupted before its tag link was written.
//   - The owning object directory of any malformed link file (empty or
//     non-digest content), which makes the registry's digest.Parse fail with
//     "invalid checksum digest format" during the mark.
//
// Detection is kept pure (no deletion) so it is unit-testable and so the caller
// deletes only after the walk completes — mutating the tree mid-walk is unsafe.
// Paths nested inside a tag-less repository are omitted, since removing the
// repository wholesale already covers them.
func findCorruptObjects(repoRoot string) ([]string, error) {
	taglessSet := map[string]struct{}{}
	var taglessRepos []string
	var corruptLinkDirs []string

	err := filepath.Walk(repoRoot, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			// An entry that vanished mid-walk (e.g. a concurrent cleanup) is not
			// fatal — skip it rather than aborting the whole scan.
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		switch {
		case info.IsDir() && info.Name() == "_layers":
			repo := filepath.Dir(path)
			if _, statErr := os.Stat(filepath.Join(repo, "_manifests", "tags")); os.IsNotExist(statErr) {
				if _, seen := taglessSet[repo]; !seen {
					taglessSet[repo] = struct{}{}
					taglessRepos = append(taglessRepos, repo)
				}
			}
		case !info.IsDir() && info.Name() == "link":
			corrupt, checkErr := isCorruptLink(path, info)
			if checkErr != nil {
				return checkErr
			}
			if corrupt {
				corruptLinkDirs = append(corruptLinkDirs, objectDirForLink(path))
			}
		}
		return nil
	})
	if err != nil {
		// A missing repositories tree (e.g. a brand-new registry) is not an error.
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	result := append([]string{}, taglessRepos...)
	seen := map[string]struct{}{}
	for _, dir := range corruptLinkDirs {
		if _, ok := seen[dir]; ok {
			continue
		}
		seen[dir] = struct{}{}
		if pathWithinAny(dir, taglessSet) {
			continue
		}
		result = append(result, dir)
	}
	return result, nil
}

// isCorruptLink reports whether a link file is malformed (empty, oversized, or
// not a bare digest). A vanished file is treated as not-corrupt (nothing to do).
func isCorruptLink(path string, info os.FileInfo) (bool, error) {
	if info.Size() == 0 || info.Size() > maxLinkSize {
		return true, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return !validLinkContent.Match(bytes.TrimSpace(data)), nil
}

// objectDirForLink maps a corrupt link file to the directory that must be removed
// to excise it cleanly:
//
//   - _manifests/tags/<tag>/current/link  → the whole <tag> dir (a tag whose head
//     link is corrupt is unusable; leaving the tag with no current link would
//     itself break the mark with "manifest unknown").
//   - everything else (_manifests/revisions/sha256/<d>/link, _layers/sha256/<d>/link,
//     _manifests/tags/<tag>/index/sha256/<d>/link) → the immediate parent object
//     directory <d>.
func objectDirForLink(linkPath string) string {
	dir := filepath.Dir(linkPath)
	if filepath.Base(dir) == "current" {
		return filepath.Dir(dir)
	}
	return dir
}

// pathWithinAny reports whether path is nested inside any of the given root
// directories (which are themselves slated for removal).
func pathWithinAny(path string, roots map[string]struct{}) bool {
	for root := range roots {
		if path == root {
			return true
		}
		if rel, err := filepath.Rel(root, path); err == nil &&
			rel != ".." && !startsWithParent(rel) {
			return true
		}
	}
	return false
}

// startsWithParent reports whether a filepath.Rel result escapes its base
// (i.e. begins with "..").
func startsWithParent(rel string) bool {
	return rel == ".." ||
		(len(rel) >= 3 && rel[0] == '.' && rel[1] == '.' && os.IsPathSeparator(rel[2]))
}

// PurgeCorruptObjects removes registry objects that would abort the GC mark
// phase, so the subsequent garbage-collect can run to completion. repoRoot is the
// registry root directory (the same path passed as --registry-dir); the
// repositories subtree is resolved from it. It returns the number of objects
// removed.
//
// Callers MUST ensure no pushes are in flight: the proxy invokes this while
// holding the maintenance semaphore, which fences every write (the proxy is the
// only path to the backing registry). Because writes are fenced, any tag-less
// repository or malformed link found here is genuinely an interrupted-push
// remnant rather than an upload in progress — so no mtime/age heuristic is
// needed, and recent corruption is reclaimed immediately instead of lingering
// until it breaks the next GC.
func PurgeCorruptObjects(repoRoot string) (int, error) {
	paths, err := findCorruptObjects(filepath.Join(repoRoot, repositoriesSubPath))
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, p := range paths {
		if err := os.RemoveAll(p); err != nil {
			common.Log.Warnf("failed to remove corrupt registry object %s: %v", p, err)
			continue
		}
		common.Log.Infof("removed corrupt registry object %s", p)
		removed++
	}
	return removed, nil
}
