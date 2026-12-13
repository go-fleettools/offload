package agent

import (
	"go/build"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Public hamadryad v0.16.3 cobra functions that open a path by name but are not
// in openingFuncs: GenZshCompletionFileNoDesc (zsh_completions.go:36 ->
// genZshCompletionFile -> os.Create), GenPowerShellCompletionFileWithDesc
// (powershell_completions.go:342 -> os.Create), and CompDebugln / CompError /
// CompErrorln (completions.go:1036-1048 -> CompDebug -> os.OpenFile).
func TestReview6s13HamadryadOpeners(t *testing.T) {
	cgo := build.Default.CgoEnabled
	build.Default.CgoEnabled = false
	t.Cleanup(func() { build.Default.CgoEnabled = cgo })
	const dir = "internal/agent"
	const imp = "package agent\n\nimport \"github.com/go-hamadryad/hamadryad/cobra\"\n\n"
	for name, body := range map[string]string{
		"GenZshCompletionFileNoDesc":          "func f(p string) { _ = (&cobra.Command{}).GenZshCompletionFileNoDesc(p) }\n",
		"GenPowerShellCompletionFileWithDesc": "func f(p string) { _ = (&cobra.Command{}).GenPowerShellCompletionFileWithDesc(p) }\n",
		"CompDebugln":                         "func f() { cobra.CompDebugln(\"x\", false) }\n",
		"CompError":                           "func f() { cobra.CompError(\"x\") }\n",
		"CompErrorln":                         "func f() { cobra.CompErrorln(\"x\") }\n",
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, dir, "c.go"), []byte(imp+body), 0o644); err != nil {
				t.Fatal(err)
			}
			bad, err := scanPackage(root, dir, "linux", map[string]bool{}, map[string]bool{})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(strings.Join(bad, "\n"), name) {
				t.Errorf("%s: no finding; findings: %q", name, bad)
			}
		})
	}
}
