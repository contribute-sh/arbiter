package ledger

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
)

var (
	virtualPrefixRe = regexp.MustCompile(`^\[([a-zA-Z0-9._-]+)\]\s+(.*)$`)
	slashCmdRe      = regexp.MustCompile(`^/([a-zA-Z0-9_-]+)(?:\s+(.*))?$`)
)

// ParsedCommand holds a structured command extracted from a GitHub comment body.
type ParsedCommand struct {
	VirtualActor string
	Command      string
	Arg          string
	Rationale    string
	FreshCase    *FreshCase
	FreshPath    string
}

// ParseCommentCommand parses optional Closed Test `[virtual_name]` prefix and
// `/command [arg]` on line 1, plus optional body metadata lines (rationale:, fresh_case_path:, fresh_case JSON).
func ParseCommentCommand(body string) (*ParsedCommand, bool) {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return nil, false
	}
	lines := strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n")
	first := strings.TrimSpace(lines[0])
	if strings.HasPrefix(first, "[ledger]") || strings.HasPrefix(first, "[arbiter]") || strings.HasPrefix(first, "[clerk]") {
		return nil, false
	}

	out := &ParsedCommand{}
	if m := virtualPrefixRe.FindStringSubmatch(first); m != nil {
		out.VirtualActor = strings.TrimSpace(m[1])
		first = strings.TrimSpace(m[2])
	}

	m := slashCmdRe.FindStringSubmatch(first)
	if m == nil {
		return nil, false
	}
	out.Command = strings.ToLower(strings.TrimSpace(m[1]))
	out.Arg = strings.TrimSpace(m[2])

	// Extract optional rationale, fresh_case_path, and inline JSON fresh_case from remaining lines.
	var freeLines []string
	inJSONFence := false
	var jsonBuf []string
	for _, rawLine := range lines[1:] {
		ln := strings.TrimSpace(rawLine)
		if strings.HasPrefix(ln, "```") {
			if !inJSONFence {
				inJSONFence = true
				jsonBuf = nil
			} else {
				inJSONFence = false
				rawJSON := strings.TrimSpace(strings.Join(jsonBuf, "\n"))
				if rawJSON != "" && out.FreshCase == nil {
					var fc FreshCase
					if err := json.Unmarshal([]byte(rawJSON), &fc); err == nil {
						out.FreshCase = &fc
					}
				}
			}
			continue
		}
		if inJSONFence {
			jsonBuf = append(jsonBuf, rawLine)
			continue
		}
		if ln == "" {
			continue
		}
		low := strings.ToLower(ln)
		switch {
		case strings.HasPrefix(low, "rationale:"):
			out.Rationale = strings.TrimSpace(ln[len("rationale:"):])
		case strings.HasPrefix(low, "reason:"):
			if out.Rationale == "" {
				out.Rationale = strings.TrimSpace(ln[len("reason:"):])
			}
		case strings.HasPrefix(low, "fresh_case_path:"):
			out.FreshPath = strings.TrimSpace(ln[len("fresh_case_path:"):])
		case strings.HasPrefix(low, "fresh_case:"):
			val := strings.TrimSpace(ln[len("fresh_case:"):])
			if strings.HasPrefix(val, "{") {
				var fc FreshCase
				if err := json.Unmarshal([]byte(val), &fc); err == nil {
					out.FreshCase = &fc
				}
			} else if val != "" {
				out.FreshPath = val
			}
		default:
			freeLines = append(freeLines, ln)
		}
	}
	if out.Rationale == "" && len(freeLines) > 0 {
		out.Rationale = strings.TrimSpace(strings.Join(freeLines, "\n"))
	}
	return out, true
}

// ExpandCommentEvent normalizes raw comment events (or events carrying CommentBody / VirtualActor)
// into canonical typed Arbiter commands.
func ExpandCommentEvent(ev Event) Event {
	if ev.CommentBody == "" {
		ev.Type = canonicalCommandType(ev.Type)
		return ev
	}
	parsed, ok := ParseCommentCommand(ev.CommentBody)
	if !ok {
		ev.Type = canonicalCommandType(ev.Type)
		return ev
	}
	if ev.VirtualActor == "" && parsed.VirtualActor != "" {
		ev.VirtualActor = parsed.VirtualActor
	}
	if ev.Type == "" || ev.Type == "comment" || ev.Type == "issue_comment" {
		ev.Type = canonicalCommandType(parsed.Command)
	} else {
		ev.Type = canonicalCommandType(ev.Type)
	}

	switch ev.Type {
	case "release":
		if ev.HandbackReason == "" && parsed.Arg != "" {
			parts := strings.Fields(parsed.Arg)
			ev.HandbackReason = HandbackReason(strings.ToLower(parts[0]))
			if len(parts) > 1 && ev.Note == "" {
				ev.Note = strings.TrimSpace(strings.Join(parts[1:], " "))
			}
		}
	case "confirm":
		if ev.HeadSHA == "" && parsed.Arg != "" {
			fields := strings.Fields(parsed.Arg)
			ev.HeadSHA = fields[0]
			if len(fields) > 1 && ev.Rationale == "" {
				ev.Rationale = strings.TrimSpace(strings.Join(fields[1:], " "))
			}
		}
		if ev.Rationale == "" && parsed.Rationale != "" {
			ev.Rationale = parsed.Rationale
		}
		if ev.FreshCasePath == "" && parsed.FreshPath != "" {
			ev.FreshCasePath = parsed.FreshPath
		}
		if ev.FreshCase == nil && parsed.FreshCase != nil {
			ev.FreshCase = parsed.FreshCase
		}
	case "object":
		if ev.Reason == "" && parsed.Arg != "" {
			ev.Reason = parsed.Arg
		}
		if ev.Reason == "" && parsed.Rationale != "" {
			ev.Reason = parsed.Rationale
		}
		if ev.FreshCasePath == "" && parsed.FreshPath != "" {
			ev.FreshCasePath = parsed.FreshPath
		}
		if ev.FreshCase == nil && parsed.FreshCase != nil {
			ev.FreshCase = parsed.FreshCase
		}
	case "amend":
		if ev.AmendmentType == "" && parsed.Arg != "" {
			fields := strings.Fields(parsed.Arg)
			ev.AmendmentType = strings.ToLower(fields[0])
			if len(fields) > 1 && ev.Reason == "" {
				ev.Reason = strings.TrimSpace(strings.Join(fields[1:], " "))
			}
		}
		if ev.Reason == "" && parsed.Rationale != "" {
			ev.Reason = parsed.Rationale
		}
	case "dispute":
		if ev.Reason == "" && parsed.Arg != "" {
			ev.Reason = parsed.Arg
		}
		if ev.Reason == "" && parsed.Rationale != "" {
			ev.Reason = parsed.Rationale
		}
	case "ruling":
		if ev.RulingOutcome == "" && parsed.Arg != "" {
			fields := strings.Fields(parsed.Arg)
			ev.RulingOutcome = strings.ToLower(fields[0])
			if len(fields) > 1 && ev.Reason == "" {
				ev.Reason = strings.TrimSpace(strings.Join(fields[1:], " "))
			}
		}
		if ev.Reason == "" && parsed.Rationale != "" {
			ev.Reason = parsed.Rationale
		}
	case "stop":
		if ev.Reason == "" && parsed.Arg != "" {
			ev.Reason = parsed.Arg
		}
		if ev.Reason == "" && parsed.Rationale != "" {
			ev.Reason = parsed.Rationale
		}
	case "release_tag":
		if ev.VersionTag == "" && parsed.Arg != "" {
			ev.VersionTag = strings.Fields(parsed.Arg)[0]
		}
	}
	return ev
}

func canonicalCommandType(raw string) string {
	t := strings.TrimSpace(strings.ToLower(strings.TrimPrefix(raw, "/")))
	switch t {
	case "release-tag", "release_tagged":
		return "release_tag"
	case "pr_merged":
		return "merge"
	case "uphold":
		return "uphold"
	case "dismiss":
		return "dismiss"
	default:
		return t
	}
}

// ParseEventsFlexible parses events from JSON array `[Event,...]`, JSON object `{"events":[...]}`,
// or NDJSON (one Event JSON per line).
func ParseEventsFlexible(r io.Reader) ([]Event, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read events: %w", err)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}

	// Case 1: JSON array `[...]`
	if trimmed[0] == '[' {
		var events []Event
		if err := json.Unmarshal(trimmed, &events); err != nil {
			return nil, fmt.Errorf("parse events JSON array: %w", err)
		}
		return validateLoadedEvents(events)
	}

	// Case 2: Single JSON object `{"events": [...]}` or single event object `{...}`
	if trimmed[0] == '{' {
		// Check if multiple lines of NDJSON first
		if bytes.Contains(trimmed, []byte("\n")) {
			// Try wrapper object first; if it has "events", use it.
			var wrapper struct {
				Events []Event `json:"events"`
			}
			if err := json.Unmarshal(trimmed, &wrapper); err == nil && wrapper.Events != nil {
				return validateLoadedEvents(wrapper.Events)
			}
			// Otherwise parse as NDJSON
			return ParseNDJSON(bytes.NewReader(trimmed))
		}
		var wrapper struct {
			Events []Event `json:"events"`
		}
		if err := json.Unmarshal(trimmed, &wrapper); err == nil && wrapper.Events != nil {
			return validateLoadedEvents(wrapper.Events)
		}
		var single Event
		if err := json.Unmarshal(trimmed, &single); err != nil {
			return nil, fmt.Errorf("parse single event JSON: %w", err)
		}
		return validateLoadedEvents([]Event{single})
	}

	return ParseNDJSON(bytes.NewReader(trimmed))
}

func validateLoadedEvents(events []Event) ([]Event, error) {
	out := make([]Event, 0, len(events))
	for i, ev := range events {
		ev = ExpandCommentEvent(ev)
		if ev.CommentID <= 0 {
			return nil, fmt.Errorf("event[%d]: comment_id must be positive int64", i)
		}
		if ev.CreatedAt.IsZero() {
			return nil, fmt.Errorf("event[%d] (comment_id=%d): created_at is required", i, ev.CommentID)
		}
		if ev.Type == "" {
			return nil, fmt.Errorf("event[%d] (comment_id=%d): type is required", i, ev.CommentID)
		}
		ev.CreatedAt = ev.CreatedAt.UTC()
		out = append(out, ev)
	}
	return out, nil
}

// ParseNDJSON reads newline-delimited JSON events from r.
func ParseNDJSON(r io.Reader) ([]Event, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), maxScannerLineBytes)

	var events []Event
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			return nil, fmt.Errorf("ledger.ndjson line %d: %w", lineNum, err)
		}
		ev = ExpandCommentEvent(ev)
		if ev.CommentID <= 0 {
			return nil, fmt.Errorf("ledger.ndjson line %d: comment_id must be positive int64", lineNum)
		}
		if ev.CreatedAt.IsZero() {
			return nil, fmt.Errorf("ledger.ndjson line %d: created_at is required", lineNum)
		}
		if ev.Type == "" {
			return nil, fmt.Errorf("ledger.ndjson line %d: type is required", lineNum)
		}
		ev.CreatedAt = ev.CreatedAt.UTC()
		events = append(events, ev)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan ledger.ndjson: %w", err)
	}
	return events, nil
}
