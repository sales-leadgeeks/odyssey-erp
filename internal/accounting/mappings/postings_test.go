package mappings

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestEveryPostingIsListed looks for the keys in the packages that post, so
// that no posting needs an account nobody can choose.
func TestEveryPostingIsListed(t *testing.T) {
	listed := map[string]bool{}
	page, err := os.ReadFile("../../../docs/reference/account-mapping.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, posting := range Postings {
		if !strings.Contains(string(page), "| `"+posting.Module+"` | `"+posting.Key+"` |") {
			t.Errorf("%s is not in docs/reference/account-mapping.md", posting.Key)
		}
		if listed[posting.Key] {
			t.Errorf("%s is listed twice", posting.Key)
		}
		listed[posting.Key] = true
	}
	// goods completes these two.
	stems := map[string][]string{"ap.invoice": {".expense", ".inventory"}, "ap.debit_note": {".expense", ".inventory"}}
	key := regexp.MustCompile(`"((?:ar|ap|grn|pos|fx|freight|inventory|manufacturing|opening)\.[a-z_]+(?:\.[a-z_]+)*)"`)
	used := map[string]bool{}
	for _, root := range []string{"../../integration", "../../finance/treasury", "../../finance/banking", "../../finance/credits", "../opening"} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			source, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, match := range key.FindAllStringSubmatch(string(source), -1) {
				if ends := stems[match[1]]; ends != nil {
					for _, end := range ends {
						used[match[1]+end] = true
					}
					continue
				}
				used[match[1]] = true
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for k := range used {
		if !listed[k] {
			t.Errorf("%s is posted to and not listed", k)
		}
	}
	for k := range listed {
		if !used[k] {
			t.Errorf("%s is listed and nothing posts to it", k)
		}
	}
}

func TestFirstPostingsAreListed(t *testing.T) {
	count := 0
	for _, p := range Postings {
		if p.First() {
			count++
		}
	}
	if count != len(first) {
		t.Errorf("%d of %d are in the list", count, len(first))
	}
}
