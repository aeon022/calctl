package calendar

import (
	"encoding/base64"
	"fmt"
	"github.com/aeon022/missionctl-core/applescript"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/aeon022/calctl/internal/models"
	"github.com/google/uuid"
)

// swiftScript is the embedded EventKit fetcher. It is written to disk on first
// sync so that swift can JIT-cache it between runs.
const swiftScript = `#!/usr/bin/swift
import EventKit
import Foundation

let args = CommandLine.arguments
guard args.count >= 3 else { fputs("usage: fetch_events.swift FROM TO\n", stderr); exit(1) }

let fmt2 = ISO8601DateFormatter()
fmt2.formatOptions = [.withInternetDateTime]

guard let from = fmt2.date(from: args[1]), let to = fmt2.date(from: args[2]) else {
    fputs("bad date args\n", stderr); exit(1)
}

let store = EKEventStore()
let sema = DispatchSemaphore(value: 0)

store.requestFullAccessToEvents { granted, _ in
    defer { sema.signal() }
    guard granted else { fputs("Calendar access denied\n", stderr); return }

    let pred = store.predicateForEvents(withStart: from, end: to, calendars: nil)
    let events = store.events(matching: pred)

    let local = ISO8601DateFormatter()
    local.formatOptions = [.withYear, .withMonth, .withDay, .withTime,
                           .withColonSeparatorInTime, .withDashSeparatorInDate]
    local.timeZone = TimeZone.current

    for evt in events {
        guard let cal = evt.calendar else { continue }
        if cal.type == .birthday || cal.type == .subscription { continue }
        let title = evt.title ?? ""
        let start = local.string(from: evt.startDate)
        let end   = local.string(from: evt.endDate)
        let loc   = evt.location ?? ""
        let allday = evt.isAllDay ? "1" : "0"
        let uid   = evt.eventIdentifier ?? ""
        let tz    = evt.timeZone?.identifier ?? ""
        print("TITLE:\(title)\nSTART:\(start)\nEND:\(end)\nCAL:\(cal.title)\nLOC:\(loc)\nALLDAY:\(allday)\nUID:\(uid)\nTZ:\(tz)\n---EVENT---")
    }
}
sema.wait()
`

// scriptPath returns the path where the Swift helper is stored.
func scriptPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "calctl", "fetch_events.swift")
}

// ensureScript writes the embedded Swift script to disk if it doesn't exist or is outdated.
func ensureScript() (string, error) {
	p := scriptPath()
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		return "", err
	}
	existing, _ := os.ReadFile(p)
	if string(existing) != swiftScript {
		if err := os.WriteFile(p, []byte(swiftScript), 0644); err != nil {
			return "", err
		}
	}
	return p, nil
}

// FetchEvents fetches events from Apple Calendar via EventKit (Swift helper).
// Falls back to AppleScript if swift is unavailable.
func FetchEvents(from, to time.Time) ([]models.Event, error) {
	if _, err := exec.LookPath("swift"); err == nil {
		return fetchViaEventKit(from, to)
	}
	return fetchViaAppleScript(from, to)
}

func fetchViaEventKit(from, to time.Time) ([]models.Event, error) {
	script, err := ensureScript()
	if err != nil {
		return fetchViaAppleScript(from, to)
	}

	// ISO 8601 with timezone offset
	fromStr := from.Format("2006-01-02T15:04:05-07:00")
	toStr := to.Format("2006-01-02T15:04:05-07:00")

	cmd := exec.Command("swift", script, fromStr, toStr)
	out, err := cmd.Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("swift: %s", string(exitErr.Stderr))
		}
		return nil, err
	}
	return parseEvents(strings.TrimSpace(string(out))), nil
}

// appleScriptSetDate returns AppleScript statements that point varName at
// the local wall-clock instant described by t, built via property
// assignment (year/month/day/time) instead of epoch arithmetic.
//
// The previous approach — "(current date) + (targetEpoch - nowEpoch)" —
// silently drifted by exactly the DST offset whenever "now" and the target
// date sit on opposite sides of a daylight-saving transition: computing a
// November target while running in August (CEST) landed on 01:00 instead of
// 00:00, because the epoch diff bakes in August's UTC offset rather than
// November's. Confirmed by direct osascript testing while chasing a
// "delete_event can't find events past October" bug. Building the date via
// property assignment stays entirely in AppleScript's own local-time engine
// (the same one "start date of evt" is expressed in), so it's DST-correct
// by construction. day is set twice to dodge invalid intermediate dates
// (e.g. currently day 31 while switching to a month that has fewer days).
func appleScriptSetDate(varName string, t time.Time) string {
	seconds := t.Hour()*3600 + t.Minute()*60 + t.Second()
	return fmt.Sprintf(`set %s to current date
set day of %s to 1
set year of %s to %d
set month of %s to %d
set day of %s to %d
set time of %s to %d`,
		varName, varName, varName, t.Year(), varName, int(t.Month()), varName, t.Day(), varName, seconds)
}

// CreateEvent, CreateEvents and DeleteEvent are the provider writes. They are
// variables so tests can swap them and never touch the real Calendar app.
var (
	CreateEvent  = createEvent
	CreateEvents = createEvents
	DeleteEvent  = deleteEvent
	DeleteEvents = deleteEvents
)

// createEvent creates a new event in Apple Calendar via AppleScript.
//
// Requires e.Calendar to be set — it used to silently fall back to
// "whichever calendar Calendar.app happens to list first" (firstWritableCalendar,
// removed) when no calendar was given anywhere (no --cal, no configured
// default_calendar). That's genuinely dangerous on a account with shared
// calendars: it landed a test event in a family calendar, notifying every
// member, since "first writable" is an arbitrary property of account/list
// ordering, not a deliberate choice. Every caller (cmd/add.go, the TUI
// create form, the MCP server) already resolves --cal or
// config.Active.DefaultCalendar before reaching here, so this only fires
// when the user genuinely hasn't specified or configured one anywhere.
func createEvent(e *models.Event) error {
	if e.Calendar == "" {
		return fmt.Errorf("no calendar specified — pass --cal <name>, or set default_calendar in the calctl config; run `calctl calendars` to see available names")
	}
	script := buildCreateScript(e)
	_, err := applescript.Run(script)
	return err
}

// deleteScript removes exactly one event per input line, found by EventKit
// identifier + start, else by calendar + title + start; several candidates are
// refused. Line: "ISO-start<TAB>b64(calendar)<TAB>b64(title)<TAB>b64(id)".
// EventKit asks for one day's events, where AppleScript walked every calendar's
// whole history (minutes per delete).
const deleteScript = `
import EventKit
import Foundation

let fmt = ISO8601DateFormatter()
fmt.formatOptions = [.withInternetDateTime]
func dec(_ s: Substring) -> String? { Data(base64Encoded: String(s)).flatMap { String(data: $0, encoding: .utf8) } }
// the cache holds titles without control characters, so compare like with like
func norm(_ s: String) -> String {
    String(String.UnicodeScalarView(s.unicodeScalars.filter { $0.properties.generalCategory != .control }))
        .trimmingCharacters(in: .whitespaces)
}
var targets: [(Date, String, String, String)] = []
while let line = readLine() {
    let p = line.split(separator: "\t", maxSplits: 3, omittingEmptySubsequences: false)
    guard p.count == 4, let d = fmt.date(from: String(p[0])), let cal = dec(p[1]), let title = dec(p[2]), let uid = dec(p[3]) else { fputs("bad input\n", stderr); exit(1) }
    targets.append((d, cal, title, uid))
}

let store = EKEventStore()
let sema = DispatchSemaphore(value: 0)
store.requestFullAccessToEvents { granted, _ in
    defer { sema.signal() }
    guard granted else { fputs("Calendar access denied\n", stderr); exit(1) }
    for (start, cal, title, uid) in targets {
        let pred = store.predicateForEvents(withStart: start.addingTimeInterval(-1), end: start.addingTimeInterval(86400), calendars: nil)
        let atStart = store.events(matching: pred).filter { evt in
            if let c = evt.calendar, c.type == .birthday || c.type == .subscription { return false }
            return abs(evt.startDate.timeIntervalSince(start)) < 1
        }
        var found = uid.isEmpty ? [] : atStart.filter { $0.eventIdentifier == uid }
        if found.isEmpty {
            found = atStart.filter { evt in
                norm(evt.title ?? "") == norm(title)
                    && (cal.isEmpty || norm(evt.calendar?.title ?? "").caseInsensitiveCompare(norm(cal)) == .orderedSame)
            }
        }
        if found.count > 1 {
            print("ERR \(found.count) events match, delete it in Calendar")
            continue
        }
        guard let evt = found.first else { print("0"); continue }
        do { try store.remove(evt, span: .thisEvent, commit: true); print("1") }
        catch { print("ERR \(error.localizedDescription)") }
    }
}
sema.wait()
`

// deleteEvent removes one event, matched by calendar + title + start: a
// stranger's invite with the same title and time in another calendar must not
// take the real one with it. Only an event without a stored calendar name is
// matched in every calendar. "Nothing matched" is an error.
func deleteEvent(e *models.Event) error {
	return deleteEvents([]*models.Event{e})[0]
}

// deleteEvents removes many events with a single helper run. The result has
// one entry per event, nil where it was deleted.
func deleteEvents(events []*models.Event) []error {
	errs := make([]error, len(events))
	fail := func(err error) []error {
		for i := range errs {
			errs[i] = err
		}
		return errs
	}
	var in strings.Builder
	for _, e := range events {
		in.WriteString(deleteLine(e))
	}
	script := filepath.Join(filepath.Dir(scriptPath()), "delete_events.swift")
	if err := os.MkdirAll(filepath.Dir(script), 0755); err != nil {
		return fail(err)
	}
	if err := os.WriteFile(script, []byte(deleteScript), 0644); err != nil {
		return fail(err)
	}
	cmd := exec.Command("swift", script)
	cmd.Stdin = strings.NewReader(in.String())
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return fail(fmt.Errorf("swift: %w: %s", err, strings.TrimSpace(stderr.String())))
	}
	return parseDeleteResult(string(out), events)
}

func deleteLine(e *models.Event) string {
	b64 := base64.StdEncoding.EncodeToString
	return fmt.Sprintf("%s\t%s\t%s\t%s\n", e.StartTime.Format("2006-01-02T15:04:05-07:00"), b64([]byte(e.Calendar)), b64([]byte(e.Title)), b64([]byte(e.ExternalID)))
}

func parseDeleteResult(out string, events []*models.Event) []error {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	errs := make([]error, len(events))
	for i, e := range events {
		var res string
		if i < len(lines) {
			res = strings.TrimSpace(lines[i])
		}
		switch {
		case strings.HasPrefix(res, "ERR "):
			errs[i] = fmt.Errorf("delete %q: %s", e.Title, res[4:])
		case res == "" || res == "0":
			errs[i] = fmt.Errorf("no matching event found (calendar %q, title %q, start %s)", e.Calendar, e.Title, e.StartTime.Format("2006-01-02T15:04:05"))
		}
	}
	return errs
}

// ListCalendars returns all calendar names from Apple Calendar, deduplicated.
// calendar "calendars" in Calendar.app already spans all accounts.
func ListCalendars() ([]string, error) {
	script := `
tell application "Calendar"
	set names to {}
	repeat with c in calendars
		set end of names to name of c
	end repeat
	return names
end tell`
	out, err := applescript.Run(script)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool)
	var cals []string
	for _, name := range strings.Split(out, ", ") {
		name = strings.TrimSpace(name)
		if name != "" && !seen[name] {
			seen[name] = true
			cals = append(cals, name)
		}
	}
	return cals, nil
}

// fetchViaAppleScript is the fallback when swift is not available.
// It is slow on large calendar sets (birthday/holiday calendars especially).
func fetchViaAppleScript(from, to time.Time) ([]models.Event, error) {
	fromEpoch := from.Unix()
	toEpoch := to.Unix()

	script := fmt.Sprintf(`
set nowUnix to (do shell script "date '+%%s'") as integer
set fromDate to (current date) + (%d - nowUnix)
set toDate   to (current date) + (%d - nowUnix)

on zp(n)
	if n < 10 then return "0" & (n as text)
	return (n as text)
end zp

on isoDate(d)
	set yr to (year of d) as text
	set mo to my zp(month of d as integer)
	set dy to my zp(day of d)
	set hr to my zp(hours of d)
	set mi to my zp(minutes of d)
	set sc to my zp(seconds of d)
	return yr & "-" & mo & "-" & dy & "T" & hr & ":" & mi & ":" & sc
end isoDate

set output to ""
tell application "Calendar"
	repeat with cal in calendars
		if writable of cal then
		set calName to name of cal
		set evts to (every event of cal whose start date >= fromDate and start date <= toDate)
		repeat with evt in evts
			set t to summary of evt
			set s to my isoDate(start date of evt)
			set e to my isoDate(end date of evt)
			set evtLoc to ""
			try
				if location of evt is not missing value then set evtLoc to location of evt
			end try
			set evtAD to 0
			try
				if allday event of evt then set evtAD to 1
			end try
			set evtUID to ""
			try
				set evtUID to uid of evt
			end try
			set output to output & "TITLE:" & t & "\nSTART:" & s & "\nEND:" & e & "\nCAL:" & calName & "\nLOC:" & evtLoc & "\nALLDAY:" & evtAD & "\nUID:" & evtUID & "\n---EVENT---\n"
		end repeat
		end if
	end repeat
end tell
return output
`, fromEpoch, toEpoch)

	out, err := applescript.Run(script)
	if err != nil {
		return nil, fmt.Errorf("applescript: %w", err)
	}
	return parseEvents(out), nil
}

// CreateEvents creates multiple events in a single AppleScript run instead of
// one run per event.
//
// calctl import (and anything else adding a batch of events, e.g. a whole
// semester schedule) used to call CreateEvent in a loop. Every call spawned
// its own osascript process, and buildCreateScript ends each one with
// "reload calendars" — so a schedule of a few dozen entries fired that many
// separate synchronous Apple Events at Calendar.app's main thread back to
// back — with Calendar.app open in the foreground, importing a semester's
// worth of events froze it hard enough that it had to be force-quit before
// the entries showed up correctly. Concatenating every event into one script
// with a single trailing reload turns N processes + N reloads into 1 of
// each. Each event is wrapped in try/on error so one bad calendar name
// doesn't abort the rest of the batch; the per-event outcome is returned in
// the same order as events so callers can still report success/failure per
// item like they did with the old loop.
func createEvents(events []*models.Event) ([]error, error) {
	if len(events) == 0 {
		return nil, nil
	}

	var b strings.Builder
	for i, e := range events {
		if e.Calendar == "" {
			b.WriteString("set output to output & \"ERR:no calendar specified\\n\"\n")
			continue
		}
		b.WriteString("try\n")
		b.WriteString(buildCreateScriptIndexed(e, i))
		b.WriteString("\tset output to output & \"OK\\n\"\n")
		b.WriteString("on error errMsg\n")
		b.WriteString("\tset output to output & \"ERR:\" & errMsg & \"\\n\"\n")
		b.WriteString("end try\n")
	}

	script := fmt.Sprintf("set output to \"\"\n%stell application \"Calendar\" to reload calendars\nreturn output", b.String())

	out, err := applescript.Run(script)
	if err != nil {
		return nil, err
	}

	results := make([]error, len(events))
	lines := strings.Split(out, "\n")
	for i := range events {
		if i >= len(lines) {
			results[i] = fmt.Errorf("no result from AppleScript batch")
			continue
		}
		line := strings.TrimSpace(lines[i])
		if strings.HasPrefix(line, "ERR:") {
			results[i] = fmt.Errorf("%s", strings.TrimPrefix(line, "ERR:"))
		}
	}
	return results, nil
}

// buildCreateScriptIndexed builds the create-event AppleScript without a
// trailing reload, with every variable suffixed by idx so many of these can
// be concatenated into one script (as CreateEvents does, and buildCreateScript
// does for a single event) without their local variables colliding.
func buildCreateScriptIndexed(e *models.Event, idx int) string {
	calName := e.Calendar

	locationLine := ""
	if e.Location != "" {
		locationLine = fmt.Sprintf(`set location of newEvent%d to "%s"`, idx, applescript.Escape(e.Location))
	}
	notesLine := ""
	if e.Notes != "" {
		notesLine = fmt.Sprintf(`set description of newEvent%d to "%s"`, idx, applescript.Escape(e.Notes))
	}
	allDayLine := ""
	if e.AllDay {
		allDayLine = fmt.Sprintf("set allday event of newEvent%d to true", idx)
	}
	recurrenceLine := ""
	if e.Recurrence != "" {
		recurrenceLine = fmt.Sprintf(`set recurrence of newEvent%d to "%s"`, idx, applescript.Escape(e.Recurrence))
	}

	escapedCal := applescript.Escape(calName)
	escapedTitle := applescript.Escape(e.Title)
	startVar := fmt.Sprintf("startDate%d", idx)
	endVar := fmt.Sprintf("endDate%d", idx)
	foundVar := fmt.Sprintf("foundCal%d", idx)
	eventVar := fmt.Sprintf("newEvent%d", idx)

	return fmt.Sprintf(`%s
%s

tell application "Calendar"
	set %s to missing value
	repeat with c in calendars
		if name of c is "%s" then
			set %s to c
			exit repeat
		end if
	end repeat
	if %s is missing value then
		error "Calendar not found: %s"
	end if
	tell %s
		set %s to make new event with properties {summary:"%s", start date:%s, end date:%s}
		%s
		%s
		%s
		%s
	end tell
end tell
`, appleScriptSetDate(startVar, e.StartTime), appleScriptSetDate(endVar, e.EndTime),
		foundVar, escapedCal, foundVar, foundVar, escapedCal, foundVar,
		eventVar, escapedTitle, startVar, endVar,
		locationLine, notesLine, allDayLine, recurrenceLine)
}

// buildCreateScript assumes e.Calendar is already set — CreateEvent checks
// that before calling this. It's buildCreateScriptIndexed(e, 0) (the create
// logic, minus the reload) plus a trailing reload: a standalone create
// needs the reload every time, where CreateEvents batches many creates and
// reloads once at the end instead.
func buildCreateScript(e *models.Event) string {
	return buildCreateScriptIndexed(e, 0) + "tell application \"Calendar\" to reload calendars\n"
}

func parseEvents(raw string) []models.Event {
	var events []models.Event
	blocks := strings.Split(clean(strings.ReplaceAll(raw, "\r", "\n")), "---EVENT---")

	for _, block := range blocks {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}

		e := models.Event{
			Source:    "apple",
			CreatedAt: time.Now(),
			UpdatedAt: time.Now(),
		}

		for _, line := range strings.Split(block, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			key, val, found := strings.Cut(line, ":")
			if !found {
				continue
			}
			val = strings.TrimSpace(val)
			switch key {
			case "TITLE":
				e.Title = val
			case "START":
				// EventKit outputs local time as "YYYY-MM-DDTHH:MM:SS" (no zone offset in local fmt)
				// AppleScript also outputs the same format.
				if t, err := time.ParseInLocation("2006-01-02T15:04:05", val, time.Local); err == nil {
					e.StartTime = t
				}
			case "END":
				if t, err := time.ParseInLocation("2006-01-02T15:04:05", val, time.Local); err == nil {
					e.EndTime = t
				}
			case "CAL":
				e.Calendar = val
			case "LOC":
				if val != "missing value" {
					e.Location = val
				}
			case "ALLDAY":
				e.AllDay = val == "1"
			case "UID":
				e.ExternalID = val
				if val != "" {
					e.ID = "apple-" + val
				}
			case "TZ":
				e.Timezone = val
			}
		}

		if e.Title == "" {
			continue
		}
		if e.ID == "" {
			e.ID = "apple-" + uuid.New().String()
		}
		events = append(events, e)
	}
	return events
}
