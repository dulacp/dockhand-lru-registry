package proxy

import (
	"os"
	"path/filepath"
	"sort"
	"testing"
)

const validDigest = "sha256:77bcab407d0d081a16ca934cdac4bf45dab8d627c33cdd3ca21f263d5a08641f"

// writeLink creates a link file at <dir>/link with the given content, making
// parent directories as needed.
func writeLink(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "link"), []byte(content), 0o644); err != nil {
		t.Fatalf("write link %s: %v", dir, err)
	}
}

// healthyRepo writes a well-formed repository: a tagged manifest with valid
// layer, revision and tag links.
func healthyRepo(t *testing.T, root, repo string) {
	t.Helper()
	base := filepath.Join(root, repo)
	writeLink(t, filepath.Join(base, "_layers", "sha256", "aaaa"), validDigest)
	writeLink(t, filepath.Join(base, "_manifests", "revisions", "sha256", "bbbb"), validDigest)
	writeLink(t, filepath.Join(base, "_manifests", "tags", "latest", "current"), validDigest)
	writeLink(t, filepath.Join(base, "_manifests", "tags", "latest", "index", "sha256", "bbbb"), validDigest)
}

// TestFindCorruptObjects_TagAndLinkCorruption is the regression for the GC-abort
// disk-fill: an interrupted push leaves a repository with layers but no
// _manifests/tags (registry Tags() -> "unknown repository"), and a half-written
// push leaves a 0-byte revision link (digest.Parse -> "invalid checksum digest
// format"). Either aborts GC's mark phase, stranding every orphaned blob. The
// purge must flag exactly those, and never a healthy repo.
func TestFindCorruptObjects_TagAndLinkCorruption(t *testing.T) {
	root := t.TempDir()

	// 1. Healthy repo — must be left untouched.
	healthyRepo(t, root, filepath.Join("cache", "codex-app-api-arm64"))

	// 2. Tag-less repo: layers + revision but no _manifests/tags (interrupted
	//    before the tag link was written). Whole repo must be removed.
	tagless := filepath.Join("27617230907-1", "test-stack-api")
	taglessPath := filepath.Join(root, tagless)
	writeLink(t, filepath.Join(taglessPath, "_layers", "sha256", "cccc"), validDigest)
	writeLink(t, filepath.Join(taglessPath, "_manifests", "revisions", "sha256", "dddd"), validDigest)

	// 3. Healthy-tagged repo carrying a 0-byte revision link (the ENT-2616 /
	//    2026-06-17 postgres-arm64 signature). Only the bad revision dir must go;
	//    the repo and its valid tag survive.
	postgres := filepath.Join("cache", "codex-app-postgres-arm64")
	healthyRepo(t, root, postgres)
	badRevision := filepath.Join(root, postgres, "_manifests", "revisions", "sha256", "26a69a49")
	writeLink(t, badRevision, "") // 0-byte

	// 4. Repo with a corrupt tag head link (current/link is garbage). The whole
	//    affected tag must go; a sibling valid tag in the same repo survives.
	brokenTagRepo := filepath.Join("cache", "codex-app-worker-arm64")
	healthyRepo(t, root, brokenTagRepo) // provides _layers + a valid "latest" tag
	badTag := filepath.Join(root, brokenTagRepo, "_manifests", "tags", "v1", "current")
	writeLink(t, badTag, "not-a-digest")

	got, err := findCorruptObjects(root)
	if err != nil {
		t.Fatalf("findCorruptObjects: %v", err)
	}

	want := []string{
		taglessPath,
		badRevision,
		filepath.Join(root, brokenTagRepo, "_manifests", "tags", "v1"), // tag dir, not just current/
	}
	sort.Strings(got)
	sort.Strings(want)
	if len(got) != len(want) {
		t.Fatalf("got %d corrupt paths, want %d\n got: %v\nwant: %v", len(got), len(want), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("corrupt path %d: got %q, want %q", i, got[i], want[i])
		}
	}
}

// TestPurgeCorruptObjects_RemovesOnlyCorruptAndUnblocksHealthy verifies the
// end-to-end removal: corrupt objects are deleted from disk while every healthy
// repo, blob link and tag remains intact.
func TestPurgeCorruptObjects_RemovesOnlyCorruptAndUnblocksHealthy(t *testing.T) {
	registryRoot := t.TempDir()
	repoRoot := filepath.Join(registryRoot, repositoriesSubPath)

	healthyRepo(t, repoRoot, filepath.Join("cache", "codex-app-api-arm64"))

	tagless := filepath.Join(repoRoot, "27617230907-1", "test-stack-api")
	writeLink(t, filepath.Join(tagless, "_layers", "sha256", "cccc"), validDigest)

	postgres := filepath.Join("cache", "codex-app-postgres-arm64")
	healthyRepo(t, repoRoot, postgres)
	badRevision := filepath.Join(repoRoot, postgres, "_manifests", "revisions", "sha256", "26a69a49")
	writeLink(t, badRevision, "")

	removed, err := PurgeCorruptObjects(registryRoot)
	if err != nil {
		t.Fatalf("PurgeCorruptObjects: %v", err)
	}
	if removed != 2 {
		t.Errorf("removed %d objects, want 2 (tag-less repo + bad revision)", removed)
	}

	// Corrupt objects gone.
	if _, err := os.Stat(tagless); !os.IsNotExist(err) {
		t.Errorf("tag-less repo should be removed, stat err = %v", err)
	}
	if _, err := os.Stat(badRevision); !os.IsNotExist(err) {
		t.Errorf("0-byte revision should be removed, stat err = %v", err)
	}

	// Healthy content survives.
	survivors := []string{
		filepath.Join(repoRoot, "cache", "codex-app-api-arm64", "_manifests", "tags", "latest", "current", "link"),
		filepath.Join(repoRoot, postgres, "_manifests", "tags", "latest", "current", "link"),
		filepath.Join(repoRoot, postgres, "_layers", "sha256", "aaaa", "link"),
	}
	for _, s := range survivors {
		if _, err := os.Stat(s); err != nil {
			t.Errorf("healthy object should survive: %s (err %v)", s, err)
		}
	}
}

// TestPurgeCorruptObjects_MissingTreeIsNoOp ensures a brand-new registry (no
// repositories directory yet) is handled without error.
func TestPurgeCorruptObjects_MissingTreeIsNoOp(t *testing.T) {
	removed, err := PurgeCorruptObjects(t.TempDir())
	if err != nil {
		t.Fatalf("PurgeCorruptObjects on empty root: %v", err)
	}
	if removed != 0 {
		t.Errorf("removed %d, want 0 on an empty registry", removed)
	}
}
