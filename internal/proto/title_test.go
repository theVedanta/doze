package proto

import "testing"

func TestTitles(t *testing.T) {
	cases := map[string]string{
		"docs(readme): add contributing section": "Add contributing section",
		"feat!: drop node 16":                    "Drop node 16",
		"Fix the login bug":                      "Fix the login bug",
	}
	for in, want := range cases {
		if got := TitleFromCommit(in); got != want {
			t.Errorf("commit %q: %q want %q", in, got, want)
		}
	}
	prompts := map[string]string{
		"User request (verbatim): \"merge the PR and have everything cleaned\".\n\nContext: PR #4 ...": "Merge the PR and have everything cleaned",
		"Add a short 'Contributing' section to the README saying PRs are welcome.":                     "Add a short 'Contributing' section to the README saying PRs are welcome",
		"make a dark mode where I can switch the whole app to dark. Also add a toggle.":                "Make a dark mode where I can switch the whole app to dark",
		"Run exactly: gh api rate_limit --jq .rate.remaining ; then report the number.":                "Run exactly: gh api rate_limit --jq .rate.remaining ; then report the…",
	}
	for in, want := range prompts {
		if got := TitleFromPrompt(in); got != want {
			t.Errorf("prompt %q:\n got %q\nwant %q", in, got, want)
		}
	}
	long := TitleFromPrompt("refactor the whole rendering pipeline so that every sprite batch is uploaded once per frame instead of per draw call")
	if r := []rune(long); len(r) > titleMax+1 || r[len(r)-1] != '…' {
		t.Errorf("long title not clipped: %q", long)
	}
	if PRNumber("https://github.com/a/b/pull/12") != "#12" || PRNumber("https://x/y") != "" {
		t.Error("PRNumber")
	}
}
