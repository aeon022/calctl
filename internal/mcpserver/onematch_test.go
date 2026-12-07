package mcpserver

import (
	"testing"
	"time"

	"github.com/aeon022/calctl/internal/models"
)

func TestOneMatchRefusesAmbiguity(t *testing.T) {
	at := time.Date(2027, 1, 9, 10, 0, 0, 0, time.UTC)
	ev := []models.Event{
		{Title: "A", Calendar: "x", StartTime: at}, {Title: "A", Calendar: "x", StartTime: at},
		{Title: "A", Calendar: "y", StartTime: at},
	}
	if _, n := oneMatch(ev, "A", "x"); n != 1 {
		t.Errorf("cached twins count once, got %d", n)
	}
	if _, n := oneMatch(ev, "A", ""); n != 2 {
		t.Errorf("two calendars are ambiguous, got %d", n)
	}
}
