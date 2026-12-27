package dograh

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkflowCommitPreservesOtherStagedFiles(t *testing.T) {
	for _, name := range []string{"flow.json", `work\flow.json`, "-flow.json", "flow [draft].json"} {
		t.Run(name, func(t *testing.T) {
			dir := newTempGitRepo(t)
			if err := os.WriteFile(filepath.Join(dir, "unrelated.txt"), []byte("unrelated"), 0644); err != nil {
				t.Fatal(err)
			}
			if _, err := runGit(dir, "add", "unrelated.txt"); err != nil {
				t.Fatal(err)
			}
			_, err := GitCommitWorkflow(map[string]string{"path": filepath.Join(dir, name), "repo_dir": dir, "content_var": "flow"}, map[string]interface{}{"flow": "{}"})
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "git", "show", "--pretty=", "--name-only", "HEAD")
			cmd.Dir = dir
			out, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(out), "unrelated") {
				t.Fatalf("unrelated data committed: %s", out)
			}
			staged, err := runGit(dir, "diff", "--cached", "--name-only")
			if err != nil || strings.TrimSpace(staged) != "unrelated.txt" {
				t.Fatalf("staged file lost: %s %v", staged, err)
			}
		})
	}
}
