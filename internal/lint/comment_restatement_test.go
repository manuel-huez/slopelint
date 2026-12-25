package lint

import (
	"path/filepath"
	"testing"
)

func TestReportsCommentThatOnlyRestatesPrivateDeclaration(t *testing.T) {
	t.Parallel()

	for comment, want := range map[string]bool{
		"Validate user":                      true,
		"Validate user before cache warmup.": false,
	} {
		tmp := newTestModule(t)
		writeFile(t, filepath.Join(tmp, "sample.go"), `package sample

// `+comment+`
func validateUser(name string) bool {
	return name != ""
}
`)

		issues := lintInDir(t, tmp)
		if got := hasIssueKind(issues, "comment_noise"); got != want {
			t.Errorf(
				"%q: comment_noise = %v, want %v:\n%s",
				comment,
				got,
				want,
				joinMessages(issues),
			)
		}
	}
}
