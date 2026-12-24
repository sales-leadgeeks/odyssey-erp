package view

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// read joins the files below root that end in ext.
func read(t *testing.T, root, ext string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ext) {
			return err
		}
		content, err := os.ReadFile(path)
		files[path] = string(content)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// TestClassesHaveAStyle finds class names that no stylesheet defines and no
// script looks for. Whole modules were once written for a toolkit that is not
// loaded, and looked like it. testdata/unstyled_classes.txt lists the names that
// only mark a place; it may shrink.
func TestClassesHaveAStyle(t *testing.T) {
	css, scripts := strings.Builder{}, strings.Builder{}
	for _, content := range read(t, "../../web/static/css", ".css") {
		css.WriteString(regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(content, ""))
	}
	for _, content := range read(t, "../../web/static/js", ".js") {
		scripts.WriteString(content)
	}
	defined := map[string]bool{}
	for _, m := range regexp.MustCompile(`\.(-?[_a-zA-Z](?:[\w-]|\\.)*)`).FindAllStringSubmatch(css.String(), -1) {
		defined[strings.ReplaceAll(m[1], `\`, "")] = true
	}
	var parts []string // [class*="x"] and [class^="x"]
	for _, m := range regexp.MustCompile(`\[class[*^]="([^"]+)"\]`).FindAllStringSubmatch(css.String(), -1) {
		parts = append(parts, strings.TrimSpace(m[1]))
	}
	content, err := os.ReadFile("testdata/unstyled_classes.txt")
	if err != nil {
		t.Fatal(err)
	}
	marks := map[string]bool{}
	for _, name := range strings.Fields(string(content)) {
		marks[name] = true
	}
	action := regexp.MustCompile(`(?s)\{\{.*?\}\}`)
	attribute := regexp.MustCompile(`class="([^"]*)"`)
	style := regexp.MustCompile(`(?s)<style.*?</style>`)
	inline := regexp.MustCompile(`\.([a-zA-Z][\w-]*)`)
	name := regexp.MustCompile(`^-?[a-zA-Z][\w\-:./\[\]]*$`)
	unstyled := map[string]string{}
	for path, content := range read(t, "../../web/templates", ".html") {
		own := map[string]bool{}
		for _, block := range style.FindAllString(content, -1) {
			for _, m := range inline.FindAllStringSubmatch(block, -1) {
				own[m[1]] = true
			}
		}
		for _, m := range attribute.FindAllStringSubmatch(action.ReplaceAllString(style.ReplaceAllString(content, ""), "\x00"), -1) {
		next:
			for _, class := range strings.Fields(m[1]) {
				class = strings.TrimSuffix(strings.TrimPrefix(class, "\x00"), "\x00")
				if !name.MatchString(class) || strings.HasSuffix(class, "-") || strings.HasPrefix(class, "bi-") || strings.HasPrefix(class, "lucide-") || defined[class] || own[class] || strings.Contains(scripts.String(), class) {
					continue
				}
				for _, part := range parts {
					if strings.Contains(class, part) {
						continue next
					}
				}
				unstyled[class] = path
			}
		}
	}
	var missing []string
	for class, path := range unstyled {
		if !marks[class] {
			missing = append(missing, class+" ("+strings.TrimPrefix(path, "../../web/templates/")+")")
		}
		delete(marks, class)
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("%d class names without a style:\n%s", len(missing), strings.Join(missing, "\n"))
	}
	for class := range marks {
		t.Errorf("testdata/unstyled_classes.txt: %s has a style or is gone", class)
	}
}
