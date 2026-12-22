package gws

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// Gmail label, filter and label-modification tools.

// gmailLabelColors is Gmail's fixed label color palette (workspace-mcp
// GMAIL_LABEL_COLORS, Gmail v1 discovery revision 20260824).
var gmailLabelColors = func() map[string]bool {
	set := map[string]bool{}
	for _, c := range strings.Fields("#000000 #007286 #04502e #076239 #083018 #094228 #0b4f30 #0b804b #0d3472 #0d3b44 #149e60 #16a765 #16a766 #1a764d #1c4587 #1e53b8 #202124 #285bac #2a9c68 #2da2bb #3c78d8 #3d188e #3dc789 #41236d #42d692 #434343 #43d692 #44b984 #464646 #4986e7 #4a86e8 #521d28 #54240e #594c05 #633e04 #653e9b #662e37 #666666 #684e07 #68dfa9 #6d9eeb #711a36 #757575 #7858c3 #7a2e0b #7a4706 #822111 #83334c #89d3b2 #8a1c0a #8e63ce #98d7e4 #994a64 #999999 #a0eac9 #a2dcc1 #a46a21 #a479e2 #a4c2f4 #aa8831 #ac2b16 #b3efd3 #b65775 #b694e8 #b6cff5 #b99aff #b9e4d0 #c2185b #c2c2c2 #c6f3de #c9daf8 #cc3a21 #cca6ac #cccccc #cf8933 #d0bcf1 #d5ae49 #d93025 #e07798 #e3d7ff #e4d7f5 #e66550 #e7e7e7 #eaa041 #ebdbde #efa093 #efefef #f2b2a8 #f2c960 #f3f3f3 #f691b2 #f691b3 #f6c5be #f7a7c0 #fad165 #fb4c2f #fbc8d9 #fbd3e0 #fbe983 #fcda83 #fcdee8 #fce8b3 #fdedc1 #fef1d1 #ff7537 #ffad46 #ffad47 #ffbc6b #ffc8af #ffd6a2 #ffdeb5 #ffe6c7 #ffffff") {
		set[c] = true
	}
	return set
}()

func validateLabelColor(field, value string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	if !gmailLabelColors[normalized] {
		return "", userErrorf("%s '%s' is not a Gmail label color. Gmail accepts only its own palette of %d colors, listed at "+
			"https://developers.google.com/gmail/api/reference/rest/v1/users.labels#Label", field, value, len(gmailLabelColors))
	}
	return normalized, nil
}

func buildLabelColor(background, text *string) (map[string]string, error) {
	if background == nil && text == nil {
		return nil, nil
	}
	if background == nil || text == nil {
		return nil, userErrorf("background_color and text_color must be set together. Gmail requires both when a label color is set.")
	}
	bg, err := validateLabelColor("background_color", *background)
	if err != nil {
		return nil, err
	}
	fg, err := validateLabelColor("text_color", *text)
	if err != nil {
		return nil, err
	}
	return map[string]string{"backgroundColor": bg, "textColor": fg}, nil
}

type gmailLabel struct {
	ID                    string          `json:"id"`
	Name                  string          `json:"name"`
	Type                  string          `json:"type"`
	LabelListVisibility   string          `json:"labelListVisibility"`
	MessageListVisibility string          `json:"messageListVisibility"`
	Color                 json.RawMessage `json:"color"`
}

func listGmailLabels(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	in := struct {
		Prefix        *string `json:"prefix"`
		Compact       bool    `json:"compact"`
		IncludeSystem bool    `json:"include_system"`
	}{IncludeSystem: true}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	var resp struct {
		Labels []gmailLabel `json:"labels"`
	}
	if err := t.c.get(ctx, t.c.gmail("labels", nil), &resp); err != nil {
		return output{}, err
	}
	var labels []gmailLabel
	for _, l := range resp.Labels {
		if !in.IncludeSystem && l.Type == "system" {
			continue
		}
		if in.Prefix != nil && !strings.HasPrefix(l.Name, *in.Prefix) {
			continue
		}
		labels = append(labels, l)
	}
	if in.Compact {
		type idName struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		list := make([]idName, 0, len(labels))
		for _, l := range labels {
			list = append(list, idName{l.ID, l.Name})
		}
		sort.SliceStable(list, func(i, j int) bool { return list[i].Name < list[j].Name })
		data, _ := json.Marshal(struct {
			Count  int      `json:"count"`
			Labels []idName `json:"labels"`
		}{len(list), list})
		return textOut(pyDumps(data, false))
	}
	if len(labels) == 0 {
		parts := []string{"No"}
		if !in.IncludeSystem {
			parts = append(parts, "user")
		}
		parts = append(parts, "labels found")
		if in.Prefix != nil {
			parts = append(parts, "with prefix "+pyQuote(*in.Prefix))
		}
		return textOut(strings.Join(parts, " ") + ".")
	}
	lines := []string{fmt.Sprintf("Found %d labels:", len(labels)), ""}
	var system, user []string
	for _, l := range labels {
		line := fmt.Sprintf("  • %s (ID: %s)", l.Name, l.ID)
		if l.Type == "system" {
			system = append(system, line)
		} else {
			user = append(user, line)
		}
	}
	if len(system) > 0 {
		lines = append(append(append(lines, "📂 SYSTEM LABELS:"), system...), "")
	}
	if len(user) > 0 {
		lines = append(append(lines, "🏷️  USER LABELS:"), user...)
	}
	return textOut(strings.Join(lines, "\n"))
}

func manageGmailLabel(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	var in struct {
		Action                string  `json:"action"`
		Name                  *string `json:"name"`
		LabelID               string  `json:"label_id"`
		LabelListVisibility   string  `json:"label_list_visibility"`
		MessageListVisibility string  `json:"message_list_visibility"`
		BackgroundColor       *string `json:"background_color"`
		TextColor             *string `json:"text_color"`
		ClearColor            bool    `json:"clear_color"`
	}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	switch in.Action {
	case "create", "update", "delete":
	default:
		return output{}, userErrorf("Invalid action '%s'. Must be 'create', 'update', or 'delete'.", in.Action)
	}
	if in.Action == "create" && deref(in.Name) == "" {
		return output{}, userErrorf("Label name is required for create action.")
	}
	if in.Action != "create" && in.LabelID == "" {
		return output{}, userErrorf("Label ID is required for update and delete actions.")
	}
	var color map[string]string
	if in.Action != "delete" {
		if in.ClearColor {
			if in.Action == "create" {
				return output{}, userErrorf("clear_color is only valid for update actions.")
			}
			if in.BackgroundColor != nil || in.TextColor != nil {
				return output{}, userErrorf("clear_color cannot be combined with background_color or text_color.")
			}
		} else {
			var err error
			if color, err = buildLabelColor(in.BackgroundColor, in.TextColor); err != nil {
				return output{}, err
			}
		}
	}
	labelURL := t.c.gmail("labels/"+seg(in.LabelID), nil)
	switch in.Action {
	case "create":
		body := map[string]any{"name": *in.Name, "labelListVisibility": orDefault(in.LabelListVisibility, "labelShow"),
			"messageListVisibility": orDefault(in.MessageListVisibility, "show")}
		if color != nil {
			body["color"] = color
		}
		var created gmailLabel
		if err := t.c.do(ctx, http.MethodPost, t.c.gmail("labels", nil), body, &created); err != nil {
			return output{}, err
		}
		return textOut(fmt.Sprintf("Label created successfully!\nName: %s\nID: %s", created.Name, created.ID))
	case "update":
		var current gmailLabel
		if err := t.c.get(ctx, labelURL, &current); err != nil {
			return output{}, err
		}
		name := current.Name
		if in.Name != nil {
			name = *in.Name
		}
		body := map[string]any{"id": in.LabelID, "name": name,
			"labelListVisibility":   orDefault(in.LabelListVisibility, orDefault(current.LabelListVisibility, "labelShow")),
			"messageListVisibility": orDefault(in.MessageListVisibility, orDefault(current.MessageListVisibility, "show"))}
		switch {
		case in.ClearColor:
		case color != nil:
			body["color"] = color
		case present(current.Color) && string(current.Color) != "{}":
			body["color"] = current.Color
		}
		var updated gmailLabel
		if err := t.c.do(ctx, http.MethodPut, labelURL, body, &updated); err != nil {
			return output{}, err
		}
		return textOut(fmt.Sprintf("Label updated successfully!\nName: %s\nID: %s", updated.Name, updated.ID))
	}
	var label gmailLabel
	if err := t.c.get(ctx, labelURL, &label); err != nil {
		return output{}, err
	}
	if err := t.c.do(ctx, http.MethodDelete, labelURL, nil, nil); err != nil {
		return output{}, err
	}
	return textOut(fmt.Sprintf("Label '%s' (ID: %s) deleted successfully!", label.Name, in.LabelID))
}

func listGmailFilters(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	var resp struct {
		Filter  []jobj `json:"filter"`
		Filters []jobj `json:"filters"`
	}
	if err := t.c.get(ctx, t.c.gmail("settings/filters", nil), &resp); err != nil {
		return output{}, err
	}
	filters := resp.Filter
	if len(filters) == 0 {
		filters = resp.Filters
	}
	if len(filters) == 0 {
		return textOut("No filters found.")
	}
	lines := []string{fmt.Sprintf("Found %d filters:", len(filters)), ""}
	for _, f := range filters {
		criteria, action := f.obj("criteria"), f.obj("action")
		lines = append(lines, "🔹 Filter ID: "+f.s("id", "(no id)"), "  Criteria:")
		var cl []string
		for _, c := range []struct{ key, label string }{{"from", "From"}, {"to", "To"}, {"subject", "Subject"}, {"query", "Query"}, {"negatedQuery", "Exclude Query"}} {
			if truthy(criteria, c.key) {
				cl = append(cl, c.label+": "+pyValue(criteria[c.key]))
			}
		}
		if truthy(criteria, "hasAttachment") {
			cl = append(cl, "Has attachment")
		}
		if truthy(criteria, "excludeChats") {
			cl = append(cl, "Exclude chats")
		}
		if truthy(criteria, "size") {
			cl = append(cl, strings.TrimSpace(fmt.Sprintf("Size %s %s bytes", criteria.s("sizeComparison", ""), pyValue(criteria["size"]))))
		}
		if len(cl) == 0 {
			cl = []string{"(none)"}
		}
		for _, l := range cl {
			lines = append(lines, "    • "+l)
		}
		lines = append(lines, "  Actions:")
		var al []string
		if truthy(action, "forward") {
			al = append(al, "Forward to: "+pyValue(action["forward"]))
		}
		if ids := action.strs("removeLabelIds"); len(ids) > 0 {
			al = append(al, "Remove labels: "+strings.Join(ids, ", "))
		}
		if ids := action.strs("addLabelIds"); len(ids) > 0 {
			al = append(al, "Add labels: "+strings.Join(ids, ", "))
		}
		if len(al) == 0 {
			al = []string{"(none)"}
		}
		for _, l := range al {
			lines = append(lines, "    • "+l)
		}
		lines = append(lines, "")
	}
	return textOut(strings.TrimRight(strings.Join(lines, "\n"), " \n\t"))
}

// reprOrNone renders a filter dict as Python's f"{d or '(none)'}".
func reprOrNone(raw json.RawMessage) string {
	if !present(raw) || strings.TrimSpace(string(raw)) == "{}" {
		return "(none)"
	}
	return pyRepr(raw)
}

func searchTerm(raw json.RawMessage) string {
	text := strings.TrimSpace(pyValue(raw))
	if strings.Contains(text, " ") {
		return "(" + text + ")"
	}
	return text
}

// filterCriteriaToQuery turns filter criteria into a Gmail search query.
func filterCriteriaToQuery(criteria jobj) (string, error) {
	var parts []string
	for _, k := range []string{"from", "to", "subject"} {
		if truthy(criteria, k) {
			parts = append(parts, k+":"+searchTerm(criteria[k]))
		}
	}
	if truthy(criteria, "query") {
		parts = append(parts, "("+pyValue(criteria["query"])+")")
	}
	if truthy(criteria, "negatedQuery") {
		parts = append(parts, "-("+pyValue(criteria["negatedQuery"])+")")
	}
	if truthy(criteria, "hasAttachment") {
		parts = append(parts, "has:attachment")
	}
	if truthy(criteria, "size") {
		op, ok := criteria.str("sizeComparison")
		if op != "larger" && op != "smaller" {
			got := "None"
			if raw, has := criteria["sizeComparison"]; has {
				got = pyRepr(raw)
			} else if ok {
				got = pyQuote(op)
			}
			return "", fmt.Errorf("size criteria need sizeComparison 'larger' or 'smaller' to be translated into a search query (got %s)", got)
		}
		var size json.Number
		if err := json.Unmarshal(criteria["size"], &size); err != nil {
			var s string
			_ = json.Unmarshal(criteria["size"], &s)
			size = json.Number(strings.TrimSpace(s))
		}
		n, err := strconv.ParseFloat(string(size), 64)
		if err != nil {
			return "", fmt.Errorf("invalid literal for int() with base 10: %s", pyRepr(criteria["size"]))
		}
		parts = append(parts, fmt.Sprintf("%s:%d", op, int64(n)))
	}
	return strings.Join(parts, " "), nil
}

const gmailBatchModifyLimit = 1000

func manageGmailFilter(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	in := struct {
		Action       string          `json:"action"`
		Criteria     json.RawMessage `json:"criteria"`
		FilterAction json.RawMessage `json:"filter_action"`
		FilterID     string          `json:"filter_id"`
		DryRun       bool            `json:"dry_run"`
		MaxMessages  int             `json:"max_messages"`
	}{MaxMessages: 5000}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	nonEmptyObj := func(r json.RawMessage) bool { return present(r) && strings.TrimSpace(string(r)) != "{}" }
	filterURL := func(id string) string { return t.c.gmail("settings/filters/"+seg(id), nil) }
	switch action := strings.ToLower(strings.TrimSpace(in.Action)); action {
	case "create":
		if !nonEmptyObj(in.Criteria) || !nonEmptyObj(in.FilterAction) {
			return output{}, fmt.Errorf("criteria and filter_action are required for create action")
		}
		var created jobj
		body := map[string]json.RawMessage{"criteria": in.Criteria, "action": in.FilterAction}
		if err := t.c.do(ctx, http.MethodPost, t.c.gmail("settings/filters", nil), body, &created); err != nil {
			return output{}, err
		}
		return textOut("Filter created successfully!\nFilter ID: " + created.s("id", "(unknown)"))
	case "delete":
		if in.FilterID == "" {
			return output{}, fmt.Errorf("filter_id is required for delete action")
		}
		var details jobj
		if err := t.c.get(ctx, filterURL(in.FilterID), &details); err != nil {
			return output{}, err
		}
		if err := t.c.do(ctx, http.MethodDelete, filterURL(in.FilterID), nil, nil); err != nil {
			return output{}, err
		}
		return textOut(fmt.Sprintf("Filter deleted successfully!\nFilter ID: %s\nCriteria: %s\nAction: %s", in.FilterID,
			reprOrNone(details["criteria"]), reprOrNone(details["action"])))
	case "update":
		if in.FilterID == "" {
			return output{}, fmt.Errorf("filter_id is required for update action")
		}
		if !nonEmptyObj(in.Criteria) && !nonEmptyObj(in.FilterAction) {
			return output{}, fmt.Errorf("criteria and/or filter_action are required for update action")
		}
		var old jobj
		if err := t.c.get(ctx, filterURL(in.FilterID), &old); err != nil {
			return output{}, err
		}
		body := map[string]json.RawMessage{"criteria": in.Criteria, "action": in.FilterAction}
		if !nonEmptyObj(in.Criteria) {
			body["criteria"] = rawOr(old["criteria"], "{}")
		}
		if !nonEmptyObj(in.FilterAction) {
			body["action"] = rawOr(old["action"], "{}")
		}
		var created jobj
		if err := t.c.do(ctx, http.MethodPost, t.c.gmail("settings/filters", nil), body, &created); err != nil {
			return output{}, err
		}
		if err := t.c.do(ctx, http.MethodDelete, filterURL(in.FilterID), nil, nil); err != nil {
			return output{}, userErrorf("Created the new filter %s but could not delete the old filter %s: both are active now. Delete %s manually. Cause: %v",
				created.s("id", "(unknown)"), in.FilterID, in.FilterID, err)
		}
		if created == nil {
			created = jobj{}
		}
		for k, v := range body {
			if !created.has(k) {
				created[k] = v
			}
		}
		return textOut(fmt.Sprintf("Filter updated successfully (Gmail recreates filters on update).\nOld filter ID: %s (deleted)\nNew filter ID: %s\nCriteria: %s\nAction: %s",
			in.FilterID, created.s("id", "(unknown)"), reprOrNone(created["criteria"]), reprOrNone(created["action"])))
	case "apply":
		if in.MaxMessages < 1 {
			return output{}, fmt.Errorf("max_messages must be at least 1")
		}
		criteria, filterAction := in.Criteria, in.FilterAction
		if in.FilterID != "" {
			var existing jobj
			if err := t.c.get(ctx, filterURL(in.FilterID), &existing); err != nil {
				return output{}, err
			}
			criteria, filterAction = rawOr(existing["criteria"], "{}"), rawOr(existing["action"], "{}")
		}
		if !nonEmptyObj(criteria) || !nonEmptyObj(filterAction) {
			return output{}, fmt.Errorf("apply needs filter_id, or both criteria and filter_action")
		}
		var c, a jobj
		_ = json.Unmarshal(criteria, &c)
		_ = json.Unmarshal(filterAction, &a)
		return applyFilter(ctx, t, c, a, in.DryRun, in.MaxMessages)
	default:
		return output{}, fmt.Errorf("Invalid action '%s'. Must be 'create', 'delete', 'update' or 'apply'.", action)
	}
}

func rawOr(raw json.RawMessage, def string) json.RawMessage {
	if !present(raw) {
		return json.RawMessage(def)
	}
	return raw
}

func applyFilter(ctx context.Context, t *toolCall, criteria, action jobj, dryRun bool, maxMessages int) (output, error) {
	query, err := filterCriteriaToQuery(criteria)
	if err != nil {
		return output{}, err
	}
	if query == "" {
		return output{}, fmt.Errorf("Filter criteria produce an empty search query; refusing.")
	}
	add, remove := action.strs("addLabelIds"), action.strs("removeLabelIds")
	var notes []string
	if truthy(action, "forward") {
		notes = append(notes, "Forwarding is not applied to existing mail.")
	}
	if truthy(criteria, "excludeChats") {
		notes = append(notes, "excludeChats has no search equivalent and was ignored.")
	}
	var ids []string
	pageToken := ""
	for len(ids) < maxMessages {
		q := url.Values{"q": {query}, "maxResults": {"500"}}
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		var resp struct {
			Messages []struct {
				ID string `json:"id"`
			} `json:"messages"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := t.c.get(ctx, t.c.gmail("messages", q), &resp); err != nil {
			return output{}, err
		}
		for _, m := range resp.Messages {
			ids = append(ids, m.ID)
		}
		pageToken = resp.NextPageToken
		if pageToken == "" {
			break
		}
	}
	truncated := len(ids) > maxMessages || pageToken != ""
	if len(ids) > maxMessages {
		ids = ids[:maxMessages]
	}
	applied := 0
	if !dryRun && len(ids) > 0 && (len(add) > 0 || len(remove) > 0) {
		for start := 0; start < len(ids); start += gmailBatchModifyLimit {
			chunk := ids[start:min(start+gmailBatchModifyLimit, len(ids))]
			body := map[string]any{"ids": chunk}
			if len(add) > 0 {
				body["addLabelIds"] = add
			}
			if len(remove) > 0 {
				body["removeLabelIds"] = remove
			}
			if err := t.c.do(ctx, http.MethodPost, t.c.gmail("messages/batchModify", nil), body, nil); err != nil {
				return output{}, err
			}
			applied += len(chunk)
		}
	}
	if len(add) == 0 && len(remove) == 0 {
		notes = append(notes, "The filter has no label actions; nothing to apply.")
	}
	matched := strconv.Itoa(len(ids))
	if truncated {
		matched += "+"
	}
	first := fmt.Sprintf("Applied to %d messages.", applied)
	if dryRun {
		first = "DRY RUN: nothing changed."
	}
	lines := []string{first, "Query: " + query, "Matching messages: " + matched}
	if len(add) > 0 {
		lines = append(lines, "Add labels: "+strings.Join(add, ", "))
	}
	if len(remove) > 0 {
		lines = append(lines, "Remove labels: "+strings.Join(remove, ", "))
	}
	lines = append(lines, notes...)
	if truncated && !dryRun {
		lines = append(lines, "Stopped at max_messages; raise it to process the remaining matches.")
	}
	return textOut(strings.Join(lines, "\n"))
}

func labelActions(add, remove []string) string {
	var actions []string
	if len(add) > 0 {
		actions = append(actions, "Added labels: "+strings.Join(add, ", "))
	}
	if len(remove) > 0 {
		actions = append(actions, "Removed labels: "+strings.Join(remove, ", "))
	}
	return strings.Join(actions, "; ")
}

func labelBody(add, remove []string) map[string]any {
	body := map[string]any{}
	if len(add) > 0 {
		body["addLabelIds"] = add
	}
	if len(remove) > 0 {
		body["removeLabelIds"] = remove
	}
	return body
}

func modifyGmailMessageLabels(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	var in struct {
		MessageID      string   `json:"message_id"`
		AddLabelIDs    []string `json:"add_label_ids"`
		RemoveLabelIDs []string `json:"remove_label_ids"`
	}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	if len(in.AddLabelIDs) == 0 && len(in.RemoveLabelIDs) == 0 {
		return output{}, userErrorf("At least one of add_label_ids or remove_label_ids must be provided.")
	}
	if err := t.c.do(ctx, http.MethodPost, t.c.gmail("messages/"+seg(in.MessageID)+"/modify", nil), labelBody(in.AddLabelIDs, in.RemoveLabelIDs), nil); err != nil {
		return output{}, err
	}
	return textOut(fmt.Sprintf("Message labels updated successfully!\nMessage ID: %s\n%s", in.MessageID, labelActions(in.AddLabelIDs, in.RemoveLabelIDs)))
}

func formatIDList(ids []string) string {
	const limit = 10
	if len(ids) <= limit {
		return strings.Join(ids, ", ")
	}
	return strings.Join(ids[:limit], ", ") + fmt.Sprintf(", … (+%d more)", len(ids)-limit)
}

// doRetry is do with up to three retries of transient failures.
func (c *client) doRetry(ctx context.Context, method, rawURL string, body, out any) error {
	var err error
	for attempt := 0; ; attempt++ {
		if err = c.do(ctx, method, rawURL, body, out); err == nil || !retryable(err) || attempt == 3 {
			return err
		}
		if !sleepCtx(ctx, retryDelay(attempt)) {
			return err
		}
	}
}

func modifyThreadLabels(ctx context.Context, t *toolCall, threadIDs, add, remove []string, summary string) string {
	body := labelBody(add, remove)
	var applied, missing, failed []string
	for _, id := range threadIDs {
		err := t.c.doRetry(ctx, http.MethodPost, t.c.gmail("threads/"+seg(id)+"/modify", nil), body, nil)
		var api *apiError
		switch {
		case err == nil:
			applied = append(applied, id)
		case statusOf(err) == http.StatusNotFound:
			missing = append(missing, id)
		case errors.As(err, &api):
			failed = append(failed, fmt.Sprintf("%s (failed: HTTP %d %s)", id, api.Status, api.Message))
		default:
			failed = append(failed, fmt.Sprintf("%s (failed: %v)", id, err))
		}
	}
	lines := []string{
		fmt.Sprintf("Label changes for %d thread ID(s): %s", len(threadIDs), summary),
		fmt.Sprintf("Applied: %d/%d", len(applied), len(threadIDs)),
	}
	if len(missing) > 0 {
		lines = append(lines, fmt.Sprintf("No such thread (%d): %s\n  One possible cause is passing a MESSAGE id where a THREAD id is required.", len(missing), formatIDList(missing)))
	}
	if len(failed) > 0 {
		lines = append(lines, fmt.Sprintf("Failed (%d): %s", len(failed), formatIDList(failed)))
	}
	return strings.Join(lines, "\n")
}

func batchModifyGmailMessageLabels(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	in := struct {
		MessageIDs     []string `json:"message_ids"`
		AddLabelIDs    []string `json:"add_label_ids"`
		RemoveLabelIDs []string `json:"remove_label_ids"`
		Verify         bool     `json:"verify"`
		ThreadIDs      []string `json:"thread_ids"`
	}{Verify: true}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	if len(in.AddLabelIDs) == 0 && len(in.RemoveLabelIDs) == 0 {
		return output{}, userErrorf("At least one of add_label_ids or remove_label_ids must be provided.")
	}
	if len(in.MessageIDs) == 0 && len(in.ThreadIDs) == 0 {
		return output{}, userErrorf("At least one of message_ids or thread_ids must be provided.")
	}
	summary := labelActions(in.AddLabelIDs, in.RemoveLabelIDs)
	threadReport := ""
	if len(in.ThreadIDs) > 0 {
		threadReport = modifyThreadLabels(ctx, t, in.ThreadIDs, in.AddLabelIDs, in.RemoveLabelIDs, summary)
		if len(in.MessageIDs) == 0 {
			return textOut(threadReport)
		}
	}
	body := labelBody(in.AddLabelIDs, in.RemoveLabelIDs)
	body["ids"] = in.MessageIDs
	if err := t.c.do(ctx, http.MethodPost, t.c.gmail("messages/batchModify", nil), body, nil); err != nil {
		if threadReport == "" {
			return output{}, err
		}
		return output{}, userErrorf("Label change for message_ids failed: %v\n\nThe thread_ids part was already processed:\n%s", err, threadReport)
	}
	total := len(in.MessageIDs)
	if !in.Verify {
		text := fmt.Sprintf("Requested label changes for %d message ID(s): %s\n", total, summary) +
			"NOT VERIFIED: Gmail's batchModify returns no per-message result and " +
			"silently ignores IDs it does not recognise, so this records what was " +
			"asked for, not what changed. Re-run with verify=True to confirm."
		if threadReport != "" {
			text += "\n\n" + threadReport
		}
		return textOut(text)
	}
	statuses := make([]string, total)
	parallel(total, 10, func(i int) {
		var msg struct {
			LabelIDs []string `json:"labelIds"`
		}
		err := t.c.getRetry(ctx, t.c.gmail("messages/"+seg(in.MessageIDs[i]), url.Values{"format": {"minimal"}}), &msg)
		switch {
		case statusOf(err) == http.StatusNotFound:
			statuses[i] = "unresolved"
		case err != nil:
			statuses[i] = "unverified"
		default:
			have := map[string]bool{}
			for _, l := range msg.LabelIDs {
				have[l] = true
			}
			statuses[i] = "applied"
			for _, l := range in.AddLabelIDs {
				if !have[l] {
					statuses[i] = "not_applied"
				}
			}
			for _, l := range in.RemoveLabelIDs {
				if have[l] {
					statuses[i] = "not_applied"
				}
			}
		}
	})
	groups := map[string][]string{}
	for i, s := range statuses {
		groups[s] = append(groups[s], in.MessageIDs[i])
	}
	lines := []string{
		fmt.Sprintf("Label changes for %d message ID(s): %s", total, summary),
		fmt.Sprintf("Applied: %d/%d", len(groups["applied"]), total),
	}
	if ids := groups["unresolved"]; len(ids) > 0 {
		lines = append(lines, fmt.Sprintf("No such message (%d): %s\n", len(ids), formatIDList(ids))+
			"  These IDs do not currently resolve to messages in this mailbox, "+
			"so the requested change could not be verified. One possible cause "+
			"is passing a THREAD id where a MESSAGE id is required.")
	}
	if ids := groups["not_applied"]; len(ids) > 0 {
		lines = append(lines, fmt.Sprintf("Unchanged (%d): %s\n  These messages exist but their labels do not match the request.", len(ids), formatIDList(ids)))
	}
	if ids := groups["unverified"]; len(ids) > 0 {
		lines = append(lines, fmt.Sprintf("Could not verify (%d): %s\n  The read-back failed; the change may or may not have been applied.", len(ids), formatIDList(ids)))
	}
	if threadReport != "" {
		lines = append(lines, "", threadReport)
	}
	return textOut(strings.Join(lines, "\n"))
}
