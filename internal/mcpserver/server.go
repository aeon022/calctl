package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/aeon022/missionctl-core/activity"
	"strings"
	"time"

	"github.com/aeon022/calctl/internal/calendar"
	"github.com/aeon022/calctl/internal/config"
	"github.com/aeon022/calctl/internal/models"
	"github.com/aeon022/calctl/internal/store"
	"github.com/aeon022/missionctl-core/dateutil"
	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// Serve starts the calctl MCP server on stdio.
func Serve() error {
	s := server.NewMCPServer(
		"calctl",
		"0.1.0",
		server.WithToolCapabilities(false),
	)

	s.AddTool(toolListEvents(), handleListEvents)
	s.AddTool(toolToday(), handleToday)
	s.AddTool(toolThisWeek(), handleThisWeek)
	s.AddTool(toolSync(), handleSync)
	s.AddTool(toolFreeSlots(), handleFreeSlots)
	s.AddTool(toolCreateEvent(), handleCreateEvent)
	s.AddTool(toolUpdateEvent(), handleUpdateEvent)
	s.AddTool(toolDeleteEvent(), confirmed(handleDeleteEvent))
	s.AddTool(toolDeleteEvents(), confirmed(handleDeleteEvents))

	return server.ServeStdio(s)
}

// ── Tool definitions ──────────────────────────────────────────────────────────

func toolListEvents() mcp.Tool {
	return mcp.NewTool("list_events",
		mcp.WithDescription("List calendar events between two dates. Returns events sorted by start time."),
		mcp.WithString("from",
			mcp.Required(),
			mcp.Description("Start date in YYYY-MM-DD format"),
		),
		mcp.WithString("to",
			mcp.Required(),
			mcp.Description("End date in YYYY-MM-DD format (inclusive)"),
		),
	)
}

func toolToday() mcp.Tool {
	return mcp.NewTool("today",
		mcp.WithDescription("List today's calendar events. Shortcut for list_events with today's date."),
	)
}

func toolThisWeek() mcp.Tool {
	return mcp.NewTool("this_week",
		mcp.WithDescription("List this week's calendar events (Monday to Sunday)."),
	)
}

func toolSync() mcp.Tool {
	return mcp.NewTool("sync",
		mcp.WithDescription("Sync events from Apple Calendar into the local cache. Call this before listing if data might be stale."),
		mcp.WithNumber("days",
			mcp.Description("Number of days to sync ahead (default: 14)"),
		),
	)
}

func toolFreeSlots() mcp.Tool {
	return mcp.NewTool("find_free_slots",
		mcp.WithDescription("Find free time slots within working hours for a given date range. Useful for scheduling meetings."),
		mcp.WithString("from",
			mcp.Required(),
			mcp.Description("Start date in YYYY-MM-DD format"),
		),
		mcp.WithString("to",
			mcp.Required(),
			mcp.Description("End date in YYYY-MM-DD format (inclusive)"),
		),
		mcp.WithNumber("min_minutes",
			mcp.Description("Minimum slot duration in minutes (default: 30)"),
		),
	)
}

func toolCreateEvent() mcp.Tool {
	return mcp.NewTool("create_event",
		mcp.WithDescription("Create a new event in Apple Calendar."),
		mcp.WithString("title",
			mcp.Required(),
			mcp.Description("Event title"),
		),
		mcp.WithString("start",
			mcp.Required(),
			mcp.Description("Start time in ISO 8601 format: YYYY-MM-DDTHH:MM:SS"),
		),
		mcp.WithString("end",
			mcp.Required(),
			mcp.Description("End time in ISO 8601 format: YYYY-MM-DDTHH:MM:SS"),
		),
		mcp.WithString("calendar",
			mcp.Description("Calendar name (default: system default calendar)"),
		),
		mcp.WithString("location",
			mcp.Description("Event location"),
		),
		mcp.WithString("notes",
			mcp.Description("Event notes or description"),
		),
		mcp.WithBoolean("all_day",
			mcp.Description("Whether this is an all-day event"),
		),
	)
}

func toolUpdateEvent() mcp.Tool {
	return mcp.NewTool("update_event",
		mcp.WithDescription("Change an existing event: move it, rename it, change location, notes or calendar. Only the fields you pass change; moving start keeps the duration unless end is given. Use list_events first to confirm the exact title and date. Returns the old and the new values and warns about overlaps. Only do this when the user asked for the change."),
		mcp.WithString("title", mcp.Required(), mcp.Description("Exact current event title")),
		mcp.WithString("date", mcp.Required(), mcp.Description("Day the event is on now, YYYY-MM-DD")),
		mcp.WithString("in_calendar", mcp.Description("Only look in this calendar (needed if the title exists twice that day)")),
		mcp.WithString("new_title", mcp.Description("New title")),
		mcp.WithString("start", mcp.Description("New start, YYYY-MM-DDTHH:MM:SS")),
		mcp.WithString("end", mcp.Description("New end, YYYY-MM-DDTHH:MM:SS")),
		mcp.WithString("location", mcp.Description("New location (empty string clears it)")),
		mcp.WithString("notes", mcp.Description("New notes (empty string clears them)")),
		mcp.WithString("calendar", mcp.Description("Move to this calendar")),
	)
}

func toolDeleteEvent() mcp.Tool {
	return mcp.NewTool("delete_event",
		confirmParam,
		mcp.WithDescription("Delete a calendar event by title and date. Use list_events first to confirm the exact title and date."),
		mcp.WithString("title",
			mcp.Required(),
			mcp.Description("Exact event title"),
		),
		mcp.WithString("date",
			mcp.Required(),
			mcp.Description("Event date in YYYY-MM-DD format"),
		),
		mcp.WithString("calendar",
			mcp.Description("Calendar name — speeds up lookup"),
		),
	)
}

func toolDeleteEvents() mcp.Tool {
	return mcp.NewTool("delete_events",
		confirmParam,
		mcp.WithDescription("Delete several calendar events in one go. List them to the user and get approval first."),
		mcp.WithArray("events",
			mcp.Required(),
			mcp.Description("Events to delete"),
			mcp.Items(map[string]any{
				"type":       "object",
				"properties": map[string]any{"title": map[string]any{"type": "string"}, "date": map[string]any{"type": "string", "description": "YYYY-MM-DD"}, "calendar": map[string]any{"type": "string", "description": "needed if the title exists in several calendars"}},
				"required":   []string{"title", "date"},
			}),
		),
	)
}

func handleDeleteEvents(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	var args struct {
		Events []struct {
			Title    string `json:"title"`
			Date     string `json:"date"`
			Calendar string `json:"calendar"`
		} `json:"events"`
	}
	if err := req.BindArguments(&args); err != nil || len(args.Events) == 0 {
		return mcp.NewToolResultError("events must be a non-empty list of {title, date}"), nil
	}
	s, err := store.New(config.DBPath(), config.Shared())
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	defer s.Close()

	var targets []*models.Event
	var report []string
	for _, a := range args.Events {
		date, err := parseDate(a.Date)
		if err != nil {
			report = append(report, fmt.Sprintf("Skipped %q: invalid date %q", a.Title, a.Date))
			continue
		}
		events, err := s.ListEvents(context.Background(), startOfDay(date), endOfDay(date))
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		target, n := oneMatch(events, a.Title, a.Calendar)
		switch {
		case target == nil:
			report = append(report, fmt.Sprintf("Not found: %q on %s", a.Title, a.Date))
		case n > 1:
			report = append(report, fmt.Sprintf("Skipped %q on %s: %d events match, name the calendar or delete it in Calendar", a.Title, a.Date, n))
		default:
			targets = append(targets, target)
		}
	}
	if len(targets) > 0 {
		for i, err := range calendar.DeleteEvents(targets) {
			if err != nil {
				report = append(report, "Failed: "+err.Error())
				continue
			}
			_ = s.DeleteTwins(context.Background(), targets[i])
			activity.Log("calctl", "deleted", targets[i].Title)
			report = append(report, fmt.Sprintf("Deleted: %s (%s)", targets[i].Title, targets[i].StartTime.Format("2006-01-02")))
		}
	}
	return mcp.NewToolResultText(strings.Join(report, "\n")), nil
}

// ── Handlers ──────────────────────────────────────────────────────────────────

func handleListEvents(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	from, err := parseDate(req.GetString("from", ""))
	if err != nil {
		return mcp.NewToolResultError("invalid 'from' date: " + err.Error()), nil
	}
	to, err := parseDate(req.GetString("to", ""))
	if err != nil {
		return mcp.NewToolResultError("invalid 'to' date: " + err.Error()), nil
	}
	to = endOfDay(to)

	events, err := loadEvents(from, to)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return mcp.NewToolResultText(renderEvents(events, from, to)), nil
}

func handleToday(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	now := startOfDay(time.Now())
	events, err := loadEvents(now, endOfDay(now))
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return mcp.NewToolResultText(renderEvents(events, now, endOfDay(now))), nil
}

func handleThisWeek(_ context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	from, to := thisWeekRange()
	events, err := loadEvents(from, to)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return mcp.NewToolResultText(renderEvents(events, from, to)), nil
}

func handleSync(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	days := int(req.GetFloat("days", 14))
	if days <= 0 || days > 365 {
		days = 14
	}

	from := startOfDay(time.Now())
	to := from.AddDate(0, 0, days)

	s, err := store.New(config.DBPath(), config.Shared())
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	defer s.Close()

	ctx := context.Background()
	events, err := calendar.Sync(ctx, s, from, to)
	if err != nil {
		return mcp.NewToolResultError("sync failed: " + err.Error()), nil
	}

	return mcp.NewToolResultText(fmt.Sprintf("Synced %d events (%s → %s).",
		len(events),
		from.Format("Jan 02"),
		to.Format("Jan 02 2006"),
	)), nil
}

func handleFreeSlots(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	from, err := parseDate(req.GetString("from", ""))
	if err != nil {
		return mcp.NewToolResultError("invalid 'from' date: " + err.Error()), nil
	}
	to, err := parseDate(req.GetString("to", ""))
	if err != nil {
		return mcp.NewToolResultError("invalid 'to' date: " + err.Error()), nil
	}
	to = endOfDay(to)
	minMin := int(req.GetFloat("min_minutes", float64(config.Active.MinFreeSlot)))
	if minMin <= 0 {
		minMin = 30
	}

	events, err := loadEvents(from, to)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	cfg := config.Active
	slots := calendar.FindFreeSlots(events, from, to, calendar.WorkingHours{
		From: cfg.WorkingHoursFrom,
		To:   cfg.WorkingHoursTo,
	}, minMin)

	if len(slots) == 0 {
		return mcp.NewToolResultText("No free slots found in the given range."), nil
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Free slots (%d+ min) from %s to %s:\n\n",
		minMin, from.Format("Mon Jan 02"), to.Format("Mon Jan 02"))

	var lastDate string
	for _, sl := range slots {
		if sl.Date != lastDate {
			fmt.Fprintf(&b, "%s\n", sl.Start.Format("Mon, Jan 02"))
			lastDate = sl.Date
		}
		fmt.Fprintf(&b, "  %s – %s  (%s)\n",
			sl.Start.Format("15:04"),
			sl.End.Format("15:04"),
			models.FormatDuration(sl.Duration),
		)
	}
	return mcp.NewToolResultText(b.String()), nil
}

func handleCreateEvent(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	title := req.GetString("title", "")
	if title == "" {
		return mcp.NewToolResultError("title is required"), nil
	}

	startStr := req.GetString("start", "")
	endStr := req.GetString("end", "")

	start, err := time.ParseInLocation("2006-01-02T15:04:05", startStr, time.Local)
	if err != nil {
		return mcp.NewToolResultError("invalid start time (use YYYY-MM-DDTHH:MM:SS): " + err.Error()), nil
	}
	end, err := time.ParseInLocation("2006-01-02T15:04:05", endStr, time.Local)
	if err != nil {
		return mcp.NewToolResultError("invalid end time (use YYYY-MM-DDTHH:MM:SS): " + err.Error()), nil
	}

	now := time.Now()
	e := &models.Event{
		ID:        "calctl-" + uuid.New().String(),
		Title:     title,
		StartTime: start,
		EndTime:   end,
		Calendar:  req.GetString("calendar", config.Active.DefaultCalendar),
		Location:  req.GetString("location", ""),
		Notes:     req.GetString("notes", ""),
		AllDay:    req.GetBool("all_day", false),
		Source:    "calctl",
		CreatedAt: now,
		UpdatedAt: now,
	}

	if err := calendar.CreateEvent(e); err != nil {
		return mcp.NewToolResultError("create failed: " + err.Error()), nil
	}
	activity.Log("calctl", "added", e.Title)

	// Cache in SQLite so subsequent list_events calls show it immediately.
	if s, err := store.New(config.DBPath(), config.Shared()); err == nil {
		defer s.Close()
		_ = s.UpsertEvent(context.Background(), e)
	}

	return mcp.NewToolResultText(fmt.Sprintf(
		"Created: %s on %s %s–%s%s",
		title,
		start.Format("Mon, Jan 02 2006"),
		start.Format("15:04"),
		end.Format("15:04"),
		calendarSuffix(e.Calendar),
	)), nil
}

func handleUpdateEvent(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	title, dateStr := req.GetString("title", ""), req.GetString("date", "")
	if title == "" || dateStr == "" {
		return mcp.NewToolResultError("title and date are required"), nil
	}
	date, err := parseDate(dateStr)
	if err != nil {
		return mcp.NewToolResultError("invalid date: " + err.Error()), nil
	}
	var p calendar.Patch
	args := req.GetArguments()
	for key, dst := range map[string]**string{"new_title": &p.Title, "location": &p.Location, "notes": &p.Notes, "calendar": &p.Calendar} {
		if _, ok := args[key]; ok {
			v := req.GetString(key, "")
			*dst = &v
		}
	}
	for key, dst := range map[string]**time.Time{"start": &p.Start, "end": &p.End} {
		if v := req.GetString(key, ""); v != "" {
			t, err := calendar.ParseWhen(v)
			if err != nil {
				return mcp.NewToolResultError(key + ": " + err.Error()), nil
			}
			*dst = &t
		}
	}
	s, err := store.New(config.DBPath(), config.Shared())
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	defer s.Close()
	r, err := calendar.Update(s, title, date, req.GetString("in_calendar", ""), p)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	activity.Log("calctl", "updated", r.New.Title)
	out := "Updated.\nBefore: " + r.Old.Describe() + "\nAfter:  " + r.New.Describe()
	for _, c := range r.Conflicts {
		out += "\n⚠ overlaps with " + c.Describe()
	}
	return mcp.NewToolResultText(out), nil
}

func handleDeleteEvent(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	title := req.GetString("title", "")
	dateStr := req.GetString("date", "")
	calName := req.GetString("calendar", "")

	if title == "" || dateStr == "" {
		return mcp.NewToolResultError("title and date are required"), nil
	}

	date, err := parseDate(dateStr)
	if err != nil {
		return mcp.NewToolResultError("invalid date: " + err.Error()), nil
	}

	// find the event in cache to get its full data (start time, calendar)
	s, err := store.New(config.DBPath(), config.Shared())
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	defer s.Close()

	from := startOfDay(date)
	to := endOfDay(date)
	events, err := s.ListEvents(context.Background(), from, to)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}

	target, n := oneMatch(events, title, calName)
	if target == nil {
		return mcp.NewToolResultError(fmt.Sprintf("event %q on %s not found in cache — run sync first", title, dateStr)), nil
	}
	if n > 1 {
		return mcp.NewToolResultError(fmt.Sprintf("%d events called %q on %s: name the calendar, or delete it in Calendar", n, title, dateStr)), nil
	}

	if err := calendar.DeleteEvent(target); err != nil {
		return mcp.NewToolResultError("delete failed: " + err.Error()), nil
	}
	_ = s.DeleteTwins(context.Background(), target)
	activity.Log("calctl", "deleted", target.Title)

	return mcp.NewToolResultText(fmt.Sprintf("Deleted: %s on %s", title, date.Format("Mon, Jan 02 2006"))), nil
}

// ── Helpers ───────────────────────────────────────────────────────────────────

func loadEvents(from, to time.Time) ([]models.Event, error) {
	s, err := store.New(config.DBPath(), config.Shared())
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	defer s.Close()
	return s.ListEvents(context.Background(), from, to)
}

func renderEvents(events []models.Event, from, to time.Time) string {
	if len(events) == 0 {
		return fmt.Sprintf("No events between %s and %s.", from.Format("Mon Jan 02"), to.Format("Mon Jan 02"))
	}

	// group by day
	type evJSON struct {
		Title    string `json:"title"`
		Start    string `json:"start"`
		End      string `json:"end"`
		Calendar string `json:"calendar"`
		Location string `json:"location,omitempty"`
		AllDay   bool   `json:"all_day,omitempty"`
		Notes    string `json:"notes,omitempty"`
	}
	type dayJSON struct {
		Date   string   `json:"date"`
		Events []evJSON `json:"events"`
	}

	var days []dayJSON
	var lastDate string
	var cur *dayJSON

	for _, e := range events {
		d := e.StartTime.Format("2006-01-02")
		if d != lastDate {
			if cur != nil {
				days = append(days, *cur)
			}
			cur = &dayJSON{Date: e.StartTime.Format("Mon, Jan 02 2006")}
			lastDate = d
		}
		timeStr := e.StartTime.Format("15:04") + "–" + e.EndTime.Format("15:04")
		if e.AllDay {
			timeStr = "all day"
		}
		cur.Events = append(cur.Events, evJSON{
			Title:    e.Title,
			Start:    timeStr,
			End:      e.EndTime.Format("15:04"),
			Calendar: e.Calendar,
			Location: e.Location,
			AllDay:   e.AllDay,
			Notes:    e.Notes,
		})
	}
	if cur != nil {
		days = append(days, *cur)
	}

	b, _ := json.MarshalIndent(days, "", "  ")
	return string(b)
}

// parseDate rejects an empty date string, unlike dateutil.ParseDateArg
// (which defaults empty to now) — every caller here treats "from"/"to" as
// effectively required once GetString's own default kicks in, and quietly
// defaulting an empty one to today would change what an already-published
// tool call returns for a missing argument.
func parseDate(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, fmt.Errorf("empty date")
	}
	return dateutil.ParseDateArg(s)
}

func startOfDay(t time.Time) time.Time { return dateutil.StartOfDay(t) }

func endOfDay(t time.Time) time.Time { return dateutil.EndOfDay(t) }

func thisWeekRange() (time.Time, time.Time) { return dateutil.WeekRange(time.Now()) }

func calendarSuffix(cal string) string {
	if cal == "" {
		return ""
	}
	return " [" + cal + "]"
}

// oneMatch returns a matching event and how many different ones there are; the
// same calendar and start twice is one event cached twice.
func oneMatch(events []models.Event, title, cal string) (*models.Event, int) {
	var first *models.Event
	seen := map[string]bool{}
	for i := range events {
		if events[i].Title == title && (cal == "" || events[i].Calendar == cal) {
			if first == nil {
				first = &events[i]
			}
			seen[events[i].Calendar+"|"+events[i].StartTime.String()] = true
		}
	}
	return first, len(seen)
}
