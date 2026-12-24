package view

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"

	"github.com/odyssey-erp/odyssey-erp/web"
)

// Pages write "Indonesian / English", and main.js keeps the first or the last side of
// every text node. A value that stands behind only one of them disappears in the other
// language, and so does all that follows a second text of this kind. Such parts belong in
// elements of their own: <span>Manajer / Manager</span>: {{ .Manager }}.
func TestValuesAreShownInBothLanguages(t *testing.T) {
	action := regexp.MustCompile(`(?s)\{\{.*?\}\}`)
	skipped := regexp.MustCompile(`(?s)<(script|style|option|textarea)[\s>].*?</(script|style|option|textarea)>`)
	tag := regexp.MustCompile(`(?s)<[^>]*>`)
	err := fs.WalkDir(web.Templates, "templates", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".html") {
			return err
		}
		content, err := fs.ReadFile(web.Templates, path)
		if err != nil {
			return err
		}
		// Actions are taken out first: they can contain < and >.
		var actions []string
		text := action.ReplaceAllStringFunc(string(content), func(found string) string {
			actions = append(actions, found)
			return string(rune(0xF0000 + len(actions) - 1))
		})
		text = tag.ReplaceAllString(skipped.ReplaceAllString(text, "<>"), "<>")
		reported := map[string]bool{}
		report := func(format, what string) {
			if !reported[format+what] {
				reported[format+what] = true
				t.Errorf("%s: "+format, path, what)
			}
		}
		for _, node := range strings.Split(text, "<>") {
			if !strings.Contains(node, " / ") {
				continue
			}
			for _, shown := range renderings([]rune(node), actions) {
				sides := strings.Split(shown, " / ")
				if len(sides) == 1 {
					continue
				}
				if len(sides) > 2 {
					report("only the ends of this text are shown: %s", readable(shown, actions))
				}
				for value := range valuesIn(sides[len(sides)-1], actions) {
					if !valuesIn(sides[0], actions)[value] {
						report("%s is only shown in English", value)
					}
				}
				for value := range valuesIn(sides[0], actions) {
					if !valuesIn(sides[len(sides)-1], actions)[value] {
						report("%s is only shown in Indonesian", value)
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func valuesIn(text string, actions []string) map[string]bool {
	found := map[string]bool{}
	for _, r := range text {
		if r >= 0xF0000 {
			found[actions[r-0xF0000]] = true
		}
	}
	return found
}

func readable(text string, actions []string) string {
	var out strings.Builder
	for _, r := range text {
		if r >= 0xF0000 {
			out.WriteString(actions[r-0xF0000])
		} else {
			out.WriteRune(r)
		}
	}
	return strings.Join(strings.Fields(out.String()), " ")
}

var keyword = regexp.MustCompile(`^\{\{-?\s*(if|with|range|else|end|define|template|block|break|continue|/\*|\$[a-zA-Z]+\s*:?=)`)

// renderings returns what a text node can look like, by the branches it takes. Branches
// that begin or end outside of the node cut it in two.
func renderings(node []rune, actions []string) []string {
	var whole []string
	for rest := node; len(rest) > 0; {
		shown, used := branch(rest, actions)
		whole = append(whole, shown...)
		if used == len(rest) {
			break
		}
		rest = rest[used+1:]
	}
	return whole
}

// branch reads up to an else or end that closes something opened before.
func branch(node []rune, actions []string) (shown []string, used int) {
	shown = []string{""}
	extend := func(more []string) {
		var longer []string
		for _, a := range shown {
			for _, b := range more {
				if len(longer) < 256 {
					longer = append(longer, a+b)
				}
			}
		}
		shown = longer
	}
	for i := 0; i < len(node); i++ {
		if node[i] < 0xF0000 {
			extend([]string{string(node[i])})
			continue
		}
		found := keyword.FindStringSubmatch(actions[node[i]-0xF0000])
		switch {
		case found == nil:
			extend([]string{string(node[i])})
		case found[1] == "else" || found[1] == "end":
			return shown, i
		case found[1] == "if" || found[1] == "with" || found[1] == "range":
			var choices []string
			last := false // a plain else leaves no way around
			for {
				more, length := branch(node[i+1:], actions)
				choices = append(choices, more...)
				i += length + 1
				if i >= len(node) {
					extend(choices)
					return shown, len(node)
				}
				closing := actions[node[i]-0xF0000]
				if strings.Contains(closing, "end") && !strings.Contains(closing, "else") {
					break
				}
				last = !regexp.MustCompile(`else\s+(if|with)`).MatchString(closing)
			}
			if !last {
				choices = append(choices, "")
			}
			extend(choices)
		}
	}
	return shown, len(node)
}
