package access

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestConflictsAndTemplates: every right in them exists, and no template brings duties that check each other.
func TestConflictsAndTemplates(t *testing.T) {
	known := shared.AllPermissionNames()
	keys := map[string]bool{}
	name := func(where, text string) {
		t.Helper()
		if id, en, _ := strings.Cut(text, " / "); id == "" || en == "" || strings.Contains(en, " / ") {
			t.Errorf("%s: %q is not in two languages", where, text)
		}
	}
	for _, c := range Conflicts {
		if keys[c.Key] {
			t.Errorf("%s twice", c.Key)
		}
		keys[c.Key] = true
		name(c.Key, c.Text)
		for _, p := range append(slices.Clone(c.One), c.Other...) {
			if !slices.Contains(known, p) {
				t.Errorf("%s: there is no right %s", c.Key, p)
			}
		}
	}
	for _, template := range Templates {
		if keys[template.Key] || regexp.MustCompile(`^r\d+$`).MatchString(template.Key) {
			t.Errorf("%s twice, or like a role", template.Key)
		}
		keys[template.Key] = true
		name(template.Key, template.Name)
		name(template.Key, template.Without)
		for i, p := range template.Rights {
			if !slices.Contains(known, p) || slices.Contains(template.Rights[:i], p) {
				t.Errorf("%s: there is no right %s, or it is there twice", template.Key, p)
			}
		}
		for _, c := range combined(template.Rights) {
			t.Errorf("%s: %s", template.Key, c.Text)
		}
	}
}

// TestTemplatesAreDocumented keeps the reference to what the program offers. With UPDATE_DOCS=1 it writes it.
func TestTemplatesAreDocumented(t *testing.T) {
	const path, begin, end = "../../docs/reference/rbac.md", "<!-- templates: written by TestTemplatesAreDocumented -->\n", "<!-- end of templates -->"
	var want strings.Builder
	want.WriteString("| Duties that check each other | Rights of one side | of the other |\n| --- | --- | --- |\n")
	list := func(rights []string) string { return "`" + strings.Join(rights, "`, `") + "`" }
	english := func(text string) string { _, en, _ := strings.Cut(text, " / "); return en }
	for _, c := range Conflicts {
		want.WriteString("| " + english(c.Text) + " | " + list(c.One) + " | " + list(c.Other) + " |\n")
	}
	want.WriteString("\n| Role template | Left out on purpose | Rights |\n| --- | --- | --- |\n")
	for _, r := range Templates {
		want.WriteString("| " + r.Suggested() + " | " + english(r.Without) + " | " + list(r.Rights) + " |\n")
	}
	page, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	before, rest, found := strings.Cut(string(page), begin)
	written, after, closed := strings.Cut(rest, end)
	if !found || !closed {
		t.Fatal("the reference has no place for the templates")
	}
	if written == want.String() {
		return
	}
	if os.Getenv("UPDATE_DOCS") == "" {
		t.Fatal("docs/reference/rbac.md differs from the program; run this test with UPDATE_DOCS=1")
	}
	if err := os.WriteFile(path, []byte(before+begin+want.String()+end+after), 0o644); err != nil {
		t.Fatal(err)
	}
}
