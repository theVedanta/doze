package proto

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Task titles: one human line per task for notifications, the phone page and `lidless ls`.
// A finished task is titled by its first commit subject (the agent already wrote a good
// one-liner); before that, by the cleaned-up first sentence of the prompt.

const titleMax = 72

var (
	reConventional = regexp.MustCompile(`^[a-z]+(\([^)]*\))?!?:\s+`)
	reVerbatim     = regexp.MustCompile(`(?is)^\s*(user request|request|task)\s*(\(verbatim\))?\s*:\s*`)
	reSentenceEnd  = regexp.MustCompile(`[.!?](\s|$)`)
)

// TitleFromCommit turns "docs(readme): add contributing section" into
// "Add contributing section".
func TitleFromCommit(subject string) string {
	s := strings.TrimSpace(subject)
	s = reConventional.ReplaceAllString(s, "")
	return clip(capFirst(s))
}

// TitleFromPrompt is the first sentence of the prompt, minus delegation boilerplate
// like `User request (verbatim): "..."`.
func TitleFromPrompt(prompt string) string {
	s := strings.TrimSpace(prompt)
	s = reVerbatim.ReplaceAllString(s, "")
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(s)
	// a quoted request: take what is inside the quotes
	for _, q := range [][2]string{{`"`, `"`}, {"“", "”"}, {"'", "'"}} {
		if strings.HasPrefix(s, q[0]) {
			if j := strings.Index(s[len(q[0]):], q[1]); j > 0 {
				s = s[len(q[0]) : len(q[0])+j]
			}
			break
		}
	}
	if loc := reSentenceEnd.FindStringIndex(s); loc != nil && loc[0] > 12 {
		s = s[:loc[0]]
	}
	s = strings.TrimRight(strings.TrimSpace(s), ".:;,")
	return clip(capFirst(strings.Join(strings.Fields(s), " ")))
}

// DisplayTitle is the stored title, else one derived from the prompt.
func (t Task) DisplayTitle() string {
	if t.Title != "" {
		return t.Title
	}
	if s := TitleFromPrompt(t.Prompt); s != "" {
		return s
	}
	return "Task " + t.ID
}

// SourceLabel says where the task came from, in words.
func SourceLabel(src string) string {
	switch src {
	case "mcp":
		return "from Claude"
	case "cli":
		return "from terminal"
	case "web":
		return "from phone"
	case "schedule":
		return "scheduled"
	}
	return ""
}

// PRNumber extracts "#12" from a GitHub PR URL ("" if none).
func PRNumber(url string) string {
	i := strings.LastIndex(url, "/pull/")
	if i < 0 {
		return ""
	}
	n := strings.TrimRight(url[i+6:], "/")
	if n == "" || strings.IndexFunc(n, func(r rune) bool { return !unicode.IsDigit(r) }) >= 0 {
		return ""
	}
	return "#" + n
}

func capFirst(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	if n == 0 {
		return s
	}
	return string(unicode.ToUpper(r)) + s[n:]
}

func clip(s string) string {
	r := []rune(s)
	if len(r) <= titleMax {
		return s
	}
	cut := string(r[:titleMax])
	if i := strings.LastIndexByte(cut, ' '); i > titleMax/2 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " ,.;:") + "…"
}
