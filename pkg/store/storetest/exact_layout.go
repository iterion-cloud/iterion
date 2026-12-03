package storetest

import (
	"bufio"
	"os"
	"strings"
	"testing"
)

// ExactLayoutAppendix is the path of ADR-181 D7's frozen layout appendix
// relative to the module root (pkg/store/testdata/exact-layout-d7.tsv). Each
// store package's test holds the cells its code decides; pkg/store holds the
// appendix's shape.
const ExactLayoutAppendix = "pkg/store/testdata/exact-layout-d7.tsv"

// ExactLayoutCells reads the appendix at path, one row per domain keyed by
// its domain, then by column header. Comment lines start with #.
func ExactLayoutCells(t testing.TB, path string) map[string]map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("the D7 layout appendix: %v", err)
	}
	defer f.Close()
	var header []string
	out := map[string]map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		cells := strings.Split(line, "\t")
		if header == nil {
			header = cells
			continue
		}
		row := map[string]string{}
		for i, name := range header {
			if i < len(cells) {
				row[name] = cells[i]
			}
		}
		out[cells[0]] = row
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("the D7 layout appendix: %v", err)
	}
	if len(out) == 0 {
		t.Fatalf("the D7 layout appendix %s holds no row", path)
	}
	return out
}
