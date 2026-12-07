package calendar

import (
	"strings"
	"testing"

	"github.com/aeon022/calctl/internal/models"
)

func TestParseDeleteResult(t *testing.T) {
	ev := []*models.Event{{Title: "a"}, {Title: "b"}, {Title: "c"}, {Title: "d"}}
	errs := parseDeleteResult("2\n0\nERR read only\n", ev)
	if errs[0] != nil || errs[1] == nil || errs[2] == nil || errs[3] == nil {
		t.Fatalf("unexpected: %v", errs)
	}
}

func TestDeleteLineCarriesCalendar(t *testing.T) {
	got := deleteLine(&models.Event{Title: "a\nb", Calendar: "Privat"})
	if strings.Count(got, "\n") != 1 || !strings.Contains(got, "\tUHJpdmF0\t") || strings.Count(got, "\t") != 3 {
		t.Fatalf("%q", got)
	}
}
