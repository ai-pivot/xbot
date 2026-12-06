package registry

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestAddAndRemoveRegistry_Validation(t *testing.T) {
	home := t.TempDir()

	// Bad registry names
	for _, bad := range []string{"", ".", "..", "../etc", "a/b", `a\b`} {
		if err := AddRegistry(home, bad, "https://example.com/reg.git", "main"); err == nil {
			t.Errorf("AddRegistry should reject unsafe name %q", bad)
		}
		if err := RemoveRegistry(home, bad); err == nil {
			t.Errorf("RemoveRegistry should reject unsafe name %q", bad)
		}
	}

	// Option injection in URL / branch
	if err := AddRegistry(home, "good", "--upload-pack=id", "main"); err == nil {
		t.Fatal("AddRegistry must reject '-' prefixed URL")
	}
	if err := AddRegistry(home, "good", "https://example.com/reg.git", "--evil"); err == nil {
		t.Fatal("AddRegistry must reject '-' prefixed branch")
	}

	// Valid add + remove
	if err := AddRegistry(home, "official", "https://example.com/reg.git", "main"); err != nil {
		t.Fatalf("AddRegistry valid failed: %v", err)
	}
	if err := RemoveRegistry(home, "official"); err != nil {
		t.Fatalf("RemoveRegistry valid failed: %v", err)
	}
}

func TestInstall_RejectsTraversalAndEscapingSymlinks(t *testing.T) {
	home := t.TempDir()
	work := t.TempDir()

	cloneDir := filepath.Join(CacheDir(home), "reg1")
	if err := os.MkdirAll(filepath.Join(cloneDir, "skills", "good-skill"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(cloneDir, "skills", "good-skill", "SKILL.md"), []byte("# ok"), 0o644)

	// 1. Traversal in entry.Path
	if err := Install(home, work, "u1", &Entry{
		Registry: "reg1",
		Type:     "skill",
		Name:     "s1",
		Path:     "../../etc",
	}); err == nil {
		t.Fatal("Install must reject traversal in entry.Path")
	}

	// 2. Traversal in entry.Name
	if err := Install(home, work, "u1", &Entry{
		Registry: "reg1",
		Type:     "skill",
		Name:     "../evil",
		Path:     "skills/good-skill",
	}); err == nil {
		t.Fatal("Install must reject traversal in entry.Name")
	}

	// 3. Traversal in plugin manifest ID
	badPlugDir := filepath.Join(cloneDir, "plugins", "bad-id")
	_ = os.MkdirAll(badPlugDir, 0o755)
	_ = os.WriteFile(filepath.Join(badPlugDir, "plugin.json"), []byte(`{"id":"../escape","runtime":"script","entry":"run.sh"}`), 0o644)
	if err := Install(home, work, "u1", &Entry{
		Registry: "reg1",
		Type:     "plugin",
		Name:     "bad-id",
		Path:     "plugins/bad-id",
	}); err == nil {
		t.Fatal("Install must reject traversal in plugin manifest.ID")
	}

	// 4. Traversal in plugin entryBin ("../outside-bin")
	badBinDir := filepath.Join(cloneDir, "plugins", "bad-bin")
	_ = os.MkdirAll(filepath.Join(badBinDir, "bin", runtime.GOOS+"-"+runtime.GOARCH), 0o755)
	_ = os.WriteFile(filepath.Join(badBinDir, "plugin.json"), []byte(`{"id":"ok.plug","runtime":"stdio","entry":"../escape-bin"}`), 0o644)
	_ = os.WriteFile(filepath.Join(badBinDir, "bin", runtime.GOOS+"-"+runtime.GOARCH, "escape-bin"), []byte("bin"), 0o755)
	if err := Install(home, work, "u1", &Entry{
		Registry: "reg1",
		Type:     "plugin",
		Name:     "bad-bin",
		Path:     "plugins/bad-bin",
	}); err == nil {
		t.Fatal("Install must reject '../' in plugin entry binary path")
	}

	// 5. Escaping symlink inside skill directory rejected by copyDir
	if runtime.GOOS != "windows" {
		outsideFile := filepath.Join(t.TempDir(), "secret.txt")
		_ = os.WriteFile(outsideFile, []byte("SECRET"), 0o644)
		symSkill := filepath.Join(cloneDir, "skills", "sym-skill")
		_ = os.MkdirAll(symSkill, 0o755)
		_ = os.Symlink(outsideFile, filepath.Join(symSkill, "leak.txt"))
		if err := Install(home, work, "u1", &Entry{
			Registry: "reg1",
			Type:     "skill",
			Name:     "sym-skill",
			Path:     "skills/sym-skill",
		}); err == nil {
			t.Fatal("Install must reject symlink pointing outside source dir")
		}
	}

	// 6. Clean valid skill install succeeds
	if err := Install(home, work, "u1", &Entry{
		Registry: "reg1",
		Type:     "skill",
		Name:     "good-skill",
		Path:     "skills/good-skill",
	}); err != nil {
		t.Fatalf("valid skill Install failed: %v", err)
	}
}
