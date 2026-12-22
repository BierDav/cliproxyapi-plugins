package gws

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Contacts tools (workspace-mcp gcontacts/contacts_tools.py and
// contacts_helpers.py) over the People API.

const (
	defaultPersonFields  = "names,nicknames,emailAddresses,phoneNumbers,organizations"
	detailedPersonFields = "names,nicknames,emailAddresses,phoneNumbers,organizations,biographies," +
		"addresses,birthdays,urls,userDefined,relations,photos,metadata,memberships"
	contactGroupFields = "name,groupType,memberCount,metadata"
)

var pathSegment = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// checkPathSegment refuses IDs that are unsafe in a resource path.
func checkPathSegment(value, label string) (string, error) {
	if !pathSegment.MatchString(value) || strings.Trim(value, ".") == "" {
		return "", userErrorf("Invalid %s %s: expected only letters, digits, '.', '_' or '-'.", label, pyQuote(value))
	}
	return value, nil
}

func resourceName(value, collection, label string) (string, error) {
	prefix := collection + "/"
	id, err := checkPathSegment(strings.TrimPrefix(value, prefix), label)
	if err != nil {
		return "", err
	}
	return prefix + id, nil
}

func peopleResource(id string) (string, error) { return resourceName(id, "people", "contact_id") }
func groupResource(id string) (string, error) {
	return resourceName(id, "contactGroups", "group_id")
}

// --- formatting ------------------------------------------------------------

func formatPhoneLine(p jobj) string {
	value, typ, formatted := p.s("value", ""), p.s("type", ""), p.s("formattedType", "")
	label := typ
	switch {
	case typ == "internal":
		label = "Internal"
	case formatted != "":
		label = formatted
	}
	if label != "" {
		return value + " (" + label + ")"
	}
	return value
}

func formatEmailLine(e jobj) string {
	label := e.s("formattedType", "")
	if label == "" {
		label = e.s("type", "")
	}
	if label != "" {
		return e.s("value", "") + " (" + label + ")"
	}
	return e.s("value", "")
}

func truthy(o jobj, key string) bool {
	raw, ok := o[key]
	if !ok {
		return false
	}
	switch strings.TrimSpace(string(raw)) {
	case "null", "false", "0", `""`, "[]", "{}", "0.0":
		return false
	}
	return true
}

func formatContact(person jobj, detailed bool) string {
	id := "Unknown"
	if rn := person.s("resourceName", "Unknown"); rn != "" {
		id = strings.ReplaceAll(rn, "people/", "")
	}
	lines := []string{"Contact ID: " + id}
	if person.obj("metadata").boolean("deleted") {
		lines = append(lines, "Deleted: yes")
	}
	if names := person.objs("names"); len(names) > 0 {
		if dn := names[0].s("displayName", ""); dn != "" {
			lines = append(lines, "Name: "+dn)
		}
	}
	var nicks []string
	for _, n := range person.objs("nicknames") {
		if v := n.s("value", ""); v != "" {
			nicks = append(nicks, v)
		}
	}
	if len(nicks) > 0 {
		lines = append(lines, "Nicknames: "+strings.Join(nicks, ", "))
	}
	listed := func(entries []jobj, single, plural string, format func(jobj) string) {
		var valid []jobj
		for _, e := range entries {
			if truthy(e, "value") {
				valid = append(valid, e)
			}
		}
		switch {
		case len(valid) == 1:
			lines = append(lines, single+": "+format(valid[0]))
		case len(valid) > 1:
			lines = append(lines, plural+":")
			for _, e := range valid {
				lines = append(lines, "  - "+format(e))
			}
		}
	}
	listed(person.objs("emailAddresses"), "Email", "Emails", formatEmailLine)
	listed(person.objs("phoneNumbers"), "Phone", "Phones", formatPhoneLine)
	if orgs := person.objs("organizations"); len(orgs) > 0 {
		var parts []string
		if truthy(orgs[0], "title") {
			parts = append(parts, pyValue(orgs[0]["title"]))
		}
		if truthy(orgs[0], "name") {
			parts = append(parts, "at "+pyValue(orgs[0]["name"]))
		}
		if len(parts) > 0 {
			lines = append(lines, "Organization: "+strings.Join(parts, " "))
		}
	}
	if detailed {
		if addrs := person.objs("addresses"); len(addrs) > 0 {
			if v := addrs[0].s("formattedValue", ""); v != "" {
				lines = append(lines, "Address: "+v)
			}
		}
		if bdays := person.objs("birthdays"); len(bdays) > 0 {
			if d := bdays[0].obj("date"); len(d) > 0 {
				part := func(k string) string {
					if raw, ok := d[k]; ok {
						return pyValue(raw)
					}
					return "?"
				}
				s := part("month") + "/" + part("day")
				if truthy(d, "year") {
					s = pyValue(d["year"]) + "/" + s
				}
				lines = append(lines, "Birthday: "+s)
			}
		}
		var urls []string
		for _, u := range person.objs("urls") {
			if v := u.s("value", ""); v != "" {
				urls = append(urls, v)
			}
		}
		if len(urls) > 0 {
			lines = append(lines, "URLs: "+strings.Join(urls, ", "))
		}
		var custom []string
		for _, ud := range person.objs("userDefined") {
			if truthy(ud, "key") && truthy(ud, "value") {
				custom = append(custom, "  - "+pyValue(ud["key"])+": "+pyValue(ud["value"]))
			}
		}
		if len(custom) > 0 {
			lines = append(append(lines, "Custom Fields:"), custom...)
		}
		var rels []string
		for _, r := range person.objs("relations") {
			if !truthy(r, "person") {
				continue
			}
			label := r.s("formattedType", "")
			if label == "" {
				label = r.s("type", "")
			}
			if label != "" {
				rels = append(rels, "  - "+pyValue(r["person"])+" ("+label+")")
			} else {
				rels = append(rels, "  - "+pyValue(r["person"]))
			}
		}
		if len(rels) > 0 {
			lines = append(append(lines, "Relations:"), rels...)
		}
		if bios := person.objs("biographies"); len(bios) > 0 {
			if bio := bios[0].s("value", ""); bio != "" {
				if utf8.RuneCountInString(bio) > 200 {
					bio = string([]rune(bio)[:200]) + "..."
				}
				lines = append(lines, "Notes: "+bio)
			}
		}
		if md := person.obj("metadata"); len(md) > 0 {
			if sources := md.objs("sources"); len(sources) > 0 {
				var types []string
				for _, s := range sources {
					types = append(types, s.s("type", ""))
				}
				lines = append(lines, "Sources: "+strings.Join(types, ", "))
			}
		}
	}
	return strings.Join(lines, "\n")
}

// --- inputs and person bodies ---------------------------------------------

type phoneIn struct {
	Number *string `json:"number"`
	Value  *string `json:"value"`
	Type   *string `json:"type"`
	Label  *string `json:"label"`
}

type emailIn struct {
	Address *string `json:"address"`
	Value   *string `json:"value"`
	Type    *string `json:"type"`
	Label   *string `json:"label"`
}

type orgIn struct {
	Name           *string `json:"name"`
	Title          *string `json:"title"`
	Department     *string `json:"department"`
	JobDescription *string `json:"jobDescription"`
	Description    *string `json:"description"`
	Type           *string `json:"type"`
}

type nicknameIn struct {
	Value *string `json:"value"`
	Type  *string `json:"type"`
}

type urlIn struct {
	Value *string `json:"value"`
	Type  *string `json:"type"`
}

type userDefinedIn struct {
	Key   *string `json:"key"`
	Value *string `json:"value"`
}

type relationIn struct {
	Person *string `json:"person"`
	Type   *string `json:"type"`
}

// contactIn holds the contact fields shared by manage_contact and the batch
// entries.
type contactIn struct {
	GivenName     *string         `json:"given_name"`
	FamilyName    *string         `json:"family_name"`
	Phones        json.RawMessage `json:"phones"`
	Emails        json.RawMessage `json:"emails"`
	Organizations json.RawMessage `json:"organizations"`
	Nicknames     json.RawMessage `json:"nicknames"`
	URLs          json.RawMessage `json:"urls"`
	UserDefined   json.RawMessage `json:"user_defined"`
	Relations     json.RawMessage `json:"relations"`
	Notes         *string         `json:"notes"`
	Address       *string         `json:"address"`
	Birthday      *string         `json:"birthday"`
	Phone         *string         `json:"phone"`
	Email         *string         `json:"email"`
	Organization  *string         `json:"organization"`
	JobTitle      *string         `json:"job_title"`
}

// strictList decodes a list of entries, refusing unknown keys like
// workspace-mcp's pydantic models. Plain strings become {key: s} when
// stringKey is set. It returns nil for an absent list.
func strictList[T any](raw json.RawMessage, field, stringKey string) ([]T, error) {
	if !present(raw) {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, userErrorf("Invalid %s: expected a list", field)
	}
	out := make([]T, 0, len(items))
	for _, item := range items {
		var s string
		if stringKey != "" && json.Unmarshal(item, &s) == nil {
			item, _ = json.Marshal(map[string]string{stringKey: s})
		}
		var v T
		dec := json.NewDecoder(bytes.NewReader(item))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&v); err != nil {
			return nil, userErrorf("Invalid %s entry: %v", field, err)
		}
		out = append(out, v)
	}
	return out, nil
}

func nonEmpty(values ...*string) string {
	for _, v := range values {
		if v != nil && *v != "" {
			return *v
		}
	}
	return ""
}

// personBody holds the People API fields a create or update sets, in the
// order updatePersonFields lists them.
type personBody struct {
	fields map[string]any
}

func (b personBody) has(key string) bool { _, ok := b.fields[key]; return ok }

var personFieldOrder = []string{"names", "emailAddresses", "phoneNumbers", "organizations", "nicknames", "urls",
	"userDefined", "relations", "biographies", "addresses", "birthdays"}

// buildPersonBody ports _build_person_body.
func buildPersonBody(in *contactIn) (personBody, error) {
	body := personBody{fields: map[string]any{}}
	phones, err := strictList[phoneIn](in.Phones, "phones", "")
	if err != nil {
		return body, err
	}
	emails, err := strictList[emailIn](in.Emails, "emails", "")
	if err != nil {
		return body, err
	}
	orgs, err := strictList[orgIn](in.Organizations, "organizations", "")
	if err != nil {
		return body, err
	}
	nicknames, err := strictList[nicknameIn](in.Nicknames, "nicknames", "value")
	if err != nil {
		return body, err
	}
	urls, err := strictList[urlIn](in.URLs, "urls", "value")
	if err != nil {
		return body, err
	}
	userDefined, err := strictList[userDefinedIn](in.UserDefined, "user_defined", "")
	if err != nil {
		return body, err
	}
	relations, err := strictList[relationIn](in.Relations, "relations", "person")
	if err != nil {
		return body, err
	}
	for _, n := range nicknames {
		if n.Value == nil {
			return body, userErrorf("Invalid nicknames entry: value is required")
		}
	}
	for _, u := range urls {
		if u.Value == nil {
			return body, userErrorf("Invalid urls entry: value is required")
		}
	}
	for _, ud := range userDefined {
		if ud.Key == nil {
			return body, userErrorf("Invalid user_defined entry: key is required")
		}
	}
	for _, r := range relations {
		if r.Person == nil {
			return body, userErrorf("Invalid relations entry: person is required")
		}
	}

	name := map[string]any{}
	if in.GivenName != nil {
		name["givenName"] = *in.GivenName
	}
	if in.FamilyName != nil {
		name["familyName"] = *in.FamilyName
	}
	if len(name) > 0 {
		body.fields["names"] = []any{name}
	}

	if emails == nil && in.Email != nil {
		other := "other"
		emails = []emailIn{{Address: in.Email, Type: &other}}
	}
	if emails != nil {
		entries := []any{}
		for _, e := range emails {
			typ := nonEmpty(e.Type, e.Label)
			entry := map[string]any{"value": nonEmpty(e.Address, e.Value)}
			if typ != "" {
				entry["type"] = typ
			}
			if entry["value"] != "" {
				entries = append(entries, entry)
			}
		}
		body.fields["emailAddresses"] = entries
	}

	if phones == nil && in.Phone != nil {
		mobile := "mobile"
		phones = []phoneIn{{Number: in.Phone, Type: &mobile}}
	}
	if phones != nil {
		entries := []any{}
		for _, p := range phones {
			number := nonEmpty(p.Number, p.Value)
			if number == "" {
				continue
			}
			entry := map[string]any{"value": number}
			if typ := nonEmpty(p.Type, p.Label); typ != "" {
				entry["type"] = typ
			}
			entries = append(entries, entry)
		}
		body.fields["phoneNumbers"] = entries
	}

	if orgs == nil && (in.Organization != nil || in.JobTitle != nil) {
		orgs = []orgIn{{Name: in.Organization, Title: in.JobTitle}}
	}
	if orgs != nil {
		entries := []any{}
		for _, o := range orgs {
			entry := map[string]any{}
			set := func(key string, v ...*string) {
				if s := nonEmpty(v...); s != "" {
					entry[key] = s
				}
			}
			set("name", o.Name)
			set("title", o.Title)
			set("department", o.Department)
			if o.JobDescription != nil {
				set("jobDescription", o.JobDescription)
			} else {
				set("jobDescription", o.Description)
			}
			set("type", o.Type)
			if len(entry) > 0 {
				entries = append(entries, entry)
			}
		}
		body.fields["organizations"] = entries
	}

	typed := func(value string, typ *string) map[string]any {
		entry := map[string]any{"value": value}
		if deref(typ) != "" {
			entry["type"] = *typ
		}
		return entry
	}
	if nicknames != nil {
		entries := []any{}
		for _, n := range nicknames {
			if v := strings.TrimSpace(*n.Value); v != "" {
				entries = append(entries, typed(v, n.Type))
			}
		}
		body.fields["nicknames"] = entries
	}
	if urls != nil {
		entries := []any{}
		for _, u := range urls {
			if v := strings.TrimSpace(*u.Value); v != "" {
				entries = append(entries, typed(v, u.Type))
			}
		}
		body.fields["urls"] = entries
	}
	if userDefined != nil {
		entries := []any{}
		for _, ud := range userDefined {
			key, value := strings.TrimSpace(*ud.Key), strings.TrimSpace(deref(ud.Value))
			if key == "" {
				continue
			}
			entry := map[string]any{"key": key}
			if value != "" {
				entry["value"] = value
			}
			entries = append(entries, entry)
		}
		body.fields["userDefined"] = entries
	}
	if relations != nil {
		entries := []any{}
		for _, r := range relations {
			person := strings.TrimSpace(*r.Person)
			if person == "" {
				continue
			}
			entry := map[string]any{"person": person}
			if deref(r.Type) != "" {
				entry["type"] = *r.Type
			}
			entries = append(entries, entry)
		}
		body.fields["relations"] = entries
	}
	if in.Notes != nil {
		if *in.Notes != "" {
			body.fields["biographies"] = []any{map[string]any{"value": *in.Notes, "contentType": "TEXT_PLAIN"}}
		} else {
			body.fields["biographies"] = []any{}
		}
	}
	if in.Address != nil {
		if *in.Address != "" {
			body.fields["addresses"] = []any{map[string]any{"formattedValue": *in.Address}}
		} else {
			body.fields["addresses"] = []any{}
		}
	}
	if in.Birthday != nil {
		if b := strings.ToLower(strings.TrimSpace(*in.Birthday)); b == "clear" || b == "" {
			body.fields["birthdays"] = []any{}
		} else {
			parsed, err := parseBirthday(*in.Birthday)
			if err != nil {
				return body, err
			}
			body.fields["birthdays"] = []any{parsed}
		}
	}
	return body, nil
}

func parseBirthday(s string) (map[string]any, error) {
	parts := strings.Split(strings.TrimSpace(s), "-")
	invalid := userErrorf("Invalid birthday format '%s'. Use 'YYYY-MM-DD' or 'MM-DD'.", s)
	nums := make([]int, len(parts))
	if len(parts) != 2 && len(parts) != 3 {
		return nil, invalid
	}
	for i, p := range parts {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil {
			return nil, invalid
		}
		nums[i] = n
	}
	year := 0
	if len(nums) == 3 {
		year, nums = nums[0], nums[1:]
	}
	month, day := nums[0], nums[1]
	if month < 1 || month > 12 || day < 1 || day > 31 {
		return nil, userErrorf("Invalid birthday '%s': month must be 1-12 and day must be 1-31.", s)
	}
	checkYear := year
	if len(parts) == 2 {
		checkYear = 2000
	}
	if checkYear < 1 || checkYear > 9999 || time.Date(checkYear, time.Month(month), day, 0, 0, 0, 0, time.UTC).Day() != day {
		return nil, userErrorf("Invalid birthday '%s': not a real calendar date.", s)
	}
	date := map[string]any{"month": month, "day": day}
	if len(parts) == 3 {
		date["year"] = year
	}
	return map[string]any{"date": date}, nil
}

// --- merging -----------------------------------------------------------------

type entry = map[string]any

func es(e entry, key string) string {
	s, _ := e[key].(string)
	return s
}

func firstStr(e entry, keys ...string) string {
	for _, k := range keys {
		if s := es(e, k); s != "" {
			return s
		}
	}
	return ""
}

var nonPhoneChars = regexp.MustCompile(`[^\d+]`)

func normalizePhone(v string) string { return strings.ToLower(nonPhoneChars.ReplaceAllString(v, "")) }
func normalizeText(v string) string  { return strings.ToLower(strings.TrimSpace(v)) }

var opaqueScheme = regexp.MustCompile(`(?i)^[a-z][a-z0-9+.-]*:`)
var urlAuthority = regexp.MustCompile(`(?i)^((?:[a-z][a-z0-9+.-]*:)?//)?([^/?#@]*@)?([^/?#]*)`)

// normalizeURL lowercases the scheme and host and drops a trailing slash.
func normalizeURL(v string) string {
	s := strings.TrimSpace(v)
	var out string
	if m := opaqueScheme.FindString(s); m != "" && !strings.HasPrefix(s[len(m):], "//") {
		out = strings.ToLower(m) + s[len(m):]
	} else {
		g := urlAuthority.FindStringSubmatchIndex(s)
		part := func(i int) string {
			if g[2*i] < 0 {
				return ""
			}
			return s[g[2*i]:g[2*i+1]]
		}
		out = strings.ToLower(part(1)) + part(2) + strings.ToLower(part(3)) + s[g[1]:]
	}
	return strings.TrimSuffix(out, "/")
}

// mergeByKey implements the merge/replace/remove modes with a dedup key.
// removeKey is the key used to match removals.
func mergeByKey(existing, updates []entry, mode string, key, removeKey func(entry) (string, bool)) []entry {
	switch mode {
	case "replace":
		return updates
	case "remove":
		remove := map[string]bool{}
		for _, u := range updates {
			if k, ok := removeKey(u); ok {
				remove[k] = true
			}
		}
		out := []entry{}
		for _, e := range existing {
			k, _ := key(e)
			if !remove[k] {
				out = append(out, e)
			}
		}
		return out
	}
	out := append([]entry{}, existing...)
	seen := map[string]bool{}
	for _, e := range existing {
		k, _ := key(e)
		seen[k] = true
	}
	for _, u := range updates {
		if k, _ := key(u); !seen[k] {
			out = append(out, u)
			seen[k] = true
		}
	}
	return out
}

func valueKey(norm func(string) string, field string) func(entry) (string, bool) {
	return func(e entry) (string, bool) { return norm(es(e, field)), es(e, field) != "" }
}

func mergeField(field string, existing, updates []entry, mode string) []entry {
	switch field {
	case "phoneNumbers":
		key := func(e entry) (string, bool) { return normalizePhone(firstStr(e, "canonicalForm", "value")), true }
		remove := valueKey(normalizePhone, "value")
		if mode == "remove" {
			return mergeByKey(existing, updates, mode, valueKey(normalizePhone, "value"), remove)
		}
		return mergeByKey(existing, updates, mode, key, remove)
	case "emailAddresses":
		return mergeByKey(existing, updates, mode, valueKey(normalizeText, "value"), valueKey(normalizeText, "value"))
	case "nicknames":
		return mergeByKey(existing, updates, mode, valueKey(normalizeText, "value"), valueKey(normalizeText, "value"))
	case "urls":
		return mergeByKey(existing, updates, mode, valueKey(normalizeURL, "value"), valueKey(normalizeURL, "value"))
	case "organizations":
		key := func(e entry) (string, bool) {
			return strings.Join([]string{normalizeText(es(e, "name")), normalizeText(es(e, "title")), normalizeText(es(e, "department")),
				normalizeText(firstStr(e, "jobDescription", "description")), normalizeText(es(e, "type"))}, "\x00"), true
		}
		return mergeByKey(existing, updates, mode, key, key)
	case "relations":
		key := func(e entry) (string, bool) {
			return normalizeText(es(e, "person")) + "\x00" + normalizeText(firstStr(e, "formattedType", "type")), true
		}
		return mergeByKey(existing, updates, mode, key, key)
	case "userDefined":
		return mergeUserDefined(existing, updates, mode)
	}
	return updates
}

func mergeUserDefined(existing, updates []entry, mode string) []entry {
	key := func(e entry) string { return normalizeText(es(e, "key")) }
	switch mode {
	case "replace":
		return updates
	case "remove":
		return mergeByKey(existing, updates, mode, func(e entry) (string, bool) { return key(e), true },
			func(e entry) (string, bool) { return key(e), es(e, "key") != "" })
	}
	byKey := map[string]entry{}
	var order []string
	for _, u := range updates {
		k := key(u)
		if _, ok := byKey[k]; !ok {
			order = append(order, k)
		}
		byKey[k] = u
	}
	out := []entry{}
	seen := map[string]bool{}
	for _, e := range existing {
		if u, ok := byKey[key(e)]; ok {
			out = append(out, u)
			seen[key(e)] = true
		} else {
			out = append(out, e)
		}
	}
	for _, k := range order {
		if !seen[k] {
			out = append(out, byKey[k])
		}
	}
	return out
}

var derivedNameFields = map[string]bool{"metadata": true, "displayName": true, "displayNameLastFirst": true, "unstructuredName": true}

// mergeNames overlays the new name parts onto the contact's own name.
func mergeNames(existing []entry, updates []entry) ([]entry, error) {
	current := entry{}
	for _, n := range existing {
		md, _ := n["metadata"].(map[string]any)
		src, _ := md["source"].(map[string]any)
		if src["type"] == "CONTACT" {
			current = n
			break
		}
	}
	if unstructured := es(current, "unstructuredName"); unstructured != "" {
		var parts []string
		for _, p := range []string{"honorificPrefix", "givenName", "middleName", "familyName", "honorificSuffix"} {
			if v := es(current, p); v != "" {
				parts = append(parts, v)
			}
		}
		if unstructured != strings.Join(parts, " ") {
			return nil, userErrorf("Cannot partially update a name with an unstructuredName that cannot be represented by its structured parts.")
		}
	}
	merged := entry{}
	for k, v := range current {
		if !derivedNameFields[k] {
			merged[k] = v
		}
	}
	for k, v := range updates[0] {
		merged[k] = v
	}
	return []entry{merged}, nil
}

func toEntries(v any) []entry {
	var out []entry
	raw, _ := json.Marshal(v)
	_ = json.Unmarshal(raw, &out)
	return out
}

func toJobj(v any) jobj {
	var out jobj
	raw, _ := json.Marshal(v)
	_ = json.Unmarshal(raw, &out)
	return out
}

// --- tools -----------------------------------------------------------------

func isExpiredSyncToken(err error) bool {
	var e *apiError
	if !errors.As(err, &e) {
		return false
	}
	return e.Status == http.StatusGone || (e.Status == http.StatusBadRequest && e.hasReason("EXPIRED_SYNC_TOKEN"))
}

func listContacts(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	in := struct {
		PageSize         int     `json:"page_size"`
		PageToken        string  `json:"page_token"`
		SortOrder        string  `json:"sort_order"`
		RequestSyncToken bool    `json:"request_sync_token"`
		SyncToken        *string `json:"sync_token"`
	}{PageSize: 100}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	if in.PageSize < 1 {
		return output{}, userErrorf("page_size must be >= 1")
	}
	if in.SyncToken != nil && strings.TrimSpace(*in.SyncToken) == "" {
		return output{}, userErrorf("sync_token must not be empty")
	}
	syncing := in.RequestSyncToken || in.SyncToken != nil
	if syncing && in.SortOrder != "" {
		return output{}, userErrorf("sort_order is not supported when syncing contacts")
	}
	fields := defaultPersonFields
	q := url.Values{"pageSize": {strconv.Itoa(min(in.PageSize, 1000))}}
	if in.PageToken != "" {
		q.Set("pageToken", in.PageToken)
	}
	if in.SortOrder != "" {
		q.Set("sortOrder", in.SortOrder)
	}
	if syncing {
		fields += ",metadata"
		q.Set("requestSyncToken", "true")
	}
	if in.SyncToken != nil {
		q.Set("syncToken", *in.SyncToken)
	}
	q.Set("personFields", fields)
	var resp struct {
		Connections   []jobj `json:"connections"`
		TotalPeople   *int   `json:"totalPeople"`
		NextPageToken string `json:"nextPageToken"`
		NextSyncToken string `json:"nextSyncToken"`
	}
	if err := t.c.get(ctx, t.c.people("people/me/connections", q), &resp); err != nil {
		if in.SyncToken != nil && isExpiredSyncToken(err) {
			return textOut("Sync token expired. Start a new full sync with request_sync_token=true.")
		}
		return output{}, err
	}
	var text string
	switch {
	case len(resp.Connections) > 0:
		total := len(resp.Connections)
		if resp.TotalPeople != nil {
			total = *resp.TotalPeople
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Contacts for %s (%d of %d):\n\n", t.email, len(resp.Connections), total)
		for _, p := range resp.Connections {
			b.WriteString(formatContact(p, false) + "\n\n")
		}
		text = b.String()
	case syncing:
		text = fmt.Sprintf("No contacts returned for %s.\n\n", t.email)
	default:
		return textOut(fmt.Sprintf("No contacts found for %s.", t.email))
	}
	if resp.NextPageToken != "" {
		text += "Next page token: " + resp.NextPageToken
	}
	if resp.NextSyncToken != "" {
		text += "Next sync token: " + resp.NextSyncToken
	}
	return textOut(text)
}

func getContact(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	var in struct {
		ContactID string `json:"contact_id"`
	}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	rn, err := peopleResource(in.ContactID)
	if err != nil {
		return output{}, err
	}
	var person jobj
	if err := t.c.get(ctx, t.c.people(rn, url.Values{"personFields": {detailedPersonFields}}), &person); err != nil {
		return output{}, err
	}
	return textOut(fmt.Sprintf("Contact Details for %s:\n\n", t.email) + formatContact(person, true))
}

func searchContacts(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	in := struct {
		Query    string `json:"query"`
		PageSize int    `json:"page_size"`
	}{PageSize: 30}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	if in.PageSize < 1 {
		return output{}, userErrorf("page_size must be >= 1")
	}
	// The People API answers searches from a cache that an empty query warms.
	if _, warmed := t.srv.warmed.Load(t.email); !warmed {
		q := url.Values{"query": {""}, "readMask": {"names"}, "pageSize": {"1"}}
		if t.c.get(ctx, t.c.people("people:searchContacts", q), nil) == nil {
			t.srv.warmed.Store(t.email, true)
		}
	}
	q := url.Values{"query": {in.Query}, "readMask": {defaultPersonFields}, "pageSize": {strconv.Itoa(min(in.PageSize, 30))}}
	var resp struct {
		Results []struct {
			Person jobj `json:"person"`
		} `json:"results"`
	}
	if err := t.c.get(ctx, t.c.people("people:searchContacts", q), &resp); err != nil {
		return output{}, err
	}
	if len(resp.Results) == 0 {
		return textOut(fmt.Sprintf("No contacts found matching '%s' for %s.", in.Query, t.email))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Search Results for '%s' (%d found):\n\n", in.Query, len(resp.Results))
	for _, r := range resp.Results {
		b.WriteString(formatContact(r.Person, false) + "\n\n")
	}
	return textOut(b.String())
}

var mergeModeFields = []struct{ param, field string }{
	{"phones_mode", "phoneNumbers"}, {"emails_mode", "emailAddresses"}, {"organizations_mode", "organizations"},
	{"nicknames_mode", "nicknames"}, {"urls_mode", "urls"}, {"user_defined_mode", "userDefined"}, {"relations_mode", "relations"},
}

func manageContact(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	var in struct {
		contactIn
		Action    string `json:"action"`
		ContactID string `json:"contact_id"`
	}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	var modeArgs map[string]json.RawMessage
	_ = json.Unmarshal(raw, &modeArgs)
	modes := map[string]string{}
	for _, m := range mergeModeFields {
		modes[m.field] = "merge"
		if v, ok := modeArgs[m.param]; ok {
			var s string
			_ = json.Unmarshal(v, &s)
			modes[m.field] = s
		}
	}
	action := strings.ToLower(strings.TrimSpace(in.Action))
	if action != "create" && action != "update" && action != "delete" {
		return output{}, userErrorf("Invalid action '%s'. Must be 'create', 'update', or 'delete'.", action)
	}
	for _, m := range mergeModeFields {
		if v := modes[m.field]; v != "merge" && v != "replace" && v != "remove" {
			return output{}, userErrorf("Invalid %s '%s'. Must be 'merge', 'replace', or 'remove'.", m.param, v)
		}
	}
	if action == "create" {
		body, err := buildPersonBody(&in.contactIn)
		if err != nil {
			return output{}, err
		}
		if len(body.fields) == 0 {
			return output{}, userErrorf("At least one field (name, email, phone, etc.) must be provided.")
		}
		var created jobj
		if err := t.c.do(ctx, http.MethodPost, t.c.people("people:createContact", url.Values{"personFields": {detailedPersonFields}}), body.fields, &created); err != nil {
			return output{}, err
		}
		return textOut(fmt.Sprintf("Contact Created for %s:\n\n", t.email) + formatContact(created, true))
	}
	if in.ContactID == "" {
		return output{}, userErrorf("contact_id is required for '%s' action.", action)
	}
	rn, err := peopleResource(in.ContactID)
	if err != nil {
		return output{}, err
	}
	if action == "delete" {
		if err := t.c.do(ctx, http.MethodDelete, t.c.people(rn+":deleteContact", nil), nil, nil); err != nil {
			return output{}, err
		}
		return textOut(fmt.Sprintf("Contact %s has been deleted for %s.", in.ContactID, t.email))
	}
	const maxRetries = 3
	for attempt := 0; ; attempt++ {
		var current map[string]any
		if err := t.c.get(ctx, t.c.people(rn, url.Values{"personFields": {detailedPersonFields}}), &current); err != nil {
			return output{}, err
		}
		etag, _ := current["etag"].(string)
		if etag == "" {
			return output{}, fmt.Errorf("Unable to get contact etag for update.")
		}
		body, err := buildPersonBody(&in.contactIn)
		if err != nil {
			return output{}, err
		}
		if len(body.fields) == 0 {
			return output{}, userErrorf("At least one field (name, email, phone, etc.) must be provided.")
		}
		merged := map[string]any{}
		for k, v := range body.fields {
			merged[k] = v
		}
		if body.has("names") {
			names, err := mergeNames(toEntries(current["names"]), toEntries(body.fields["names"]))
			if err != nil {
				return output{}, err
			}
			merged["names"] = names
		}
		for _, m := range mergeModeFields {
			if body.has(m.field) {
				merged[m.field] = mergeField(m.field, toEntries(current[m.field]), toEntries(body.fields[m.field]), modes[m.field])
			}
		}
		merged["etag"] = etag
		var mask []string
		for _, f := range personFieldOrder {
			if _, ok := merged[f]; ok {
				mask = append(mask, f)
			}
		}
		q := url.Values{"updatePersonFields": {strings.Join(mask, ",")}, "personFields": {detailedPersonFields}}
		var updated jobj
		err = t.c.do(ctx, http.MethodPatch, t.c.people(rn+":updateContact", q), merged, &updated)
		if err == nil {
			return textOut(fmt.Sprintf("Contact Updated for %s:\n\n", t.email) + formatContact(updated, true))
		}
		if statusOf(err) == http.StatusPreconditionFailed && attempt < maxRetries-1 {
			continue
		}
		return output{}, err
	}
}

func listContactGroups(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	in := struct {
		PageSize  int    `json:"page_size"`
		PageToken string `json:"page_token"`
	}{PageSize: 100}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	if in.PageSize < 1 {
		return output{}, userErrorf("page_size must be >= 1")
	}
	q := url.Values{"pageSize": {strconv.Itoa(min(in.PageSize, 1000))}, "groupFields": {contactGroupFields}}
	if in.PageToken != "" {
		q.Set("pageToken", in.PageToken)
	}
	var resp struct {
		ContactGroups []jobj `json:"contactGroups"`
		NextPageToken string `json:"nextPageToken"`
	}
	if err := t.c.get(ctx, t.c.people("contactGroups", q), &resp); err != nil {
		return output{}, err
	}
	if len(resp.ContactGroups) == 0 {
		return textOut(fmt.Sprintf("No contact groups found for %s.", t.email))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Contact Groups for %s:\n\n", t.email)
	for _, g := range resp.ContactGroups {
		fmt.Fprintf(&b, "- %s\n  ID: %s\n  Type: %s\n  Members: %s\n\n", g.s("name", "Unnamed"),
			strings.ReplaceAll(g.s("resourceName", ""), "contactGroups/", ""), g.s("groupType", "USER_CONTACT_GROUP"), fieldOr(g, "memberCount", "0"))
	}
	if resp.NextPageToken != "" {
		b.WriteString("Next page token: " + resp.NextPageToken)
	}
	return textOut(b.String())
}

func getContactGroup(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	in := struct {
		GroupID    string `json:"group_id"`
		MaxMembers int    `json:"max_members"`
	}{MaxMembers: 100}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	rn, err := groupResource(in.GroupID)
	if err != nil {
		return output{}, err
	}
	if in.MaxMembers < 1 {
		return output{}, userErrorf("max_members must be >= 1")
	}
	q := url.Values{"maxMembers": {strconv.Itoa(min(in.MaxMembers, 1000))}, "groupFields": {contactGroupFields}}
	var g jobj
	if err := t.c.get(ctx, t.c.people(rn, q), &g); err != nil {
		return output{}, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Contact Group Details for %s:\n\nName: %s\nID: %s\nType: %s\nTotal Members: %s\n", t.email,
		g.s("name", "Unnamed"), in.GroupID, g.s("groupType", "USER_CONTACT_GROUP"), fieldOr(g, "memberCount", "0"))
	if members := g.strs("memberResourceNames"); len(members) > 0 {
		fmt.Fprintf(&b, "\nMembers (%d shown):\n", len(members))
		for _, m := range members {
			b.WriteString("  - " + strings.ReplaceAll(m, "people/", "") + "\n")
		}
	}
	return textOut(b.String())
}

type contactUpdateIn struct {
	contactIn
	ContactID *string `json:"contact_id"`
}

var batchFields = []string{"names", "phoneNumbers", "emailAddresses", "organizations", "nicknames", "urls",
	"userDefined", "relations", "biographies", "addresses", "birthdays"}

func manageContactsBatch(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	var in struct {
		Action     string          `json:"action"`
		Contacts   json.RawMessage `json:"contacts"`
		Updates    json.RawMessage `json:"updates"`
		ContactIDs []string        `json:"contact_ids"`
		Field      string          `json:"field"`
	}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	action := strings.ToLower(strings.TrimSpace(in.Action))
	if action != "create" && action != "update" && action != "delete" {
		return output{}, userErrorf("Invalid action '%s'. Must be 'create', 'update', or 'delete'.", action)
	}
	contacts, err := strictList[contactIn](in.Contacts, "contacts", "")
	if err != nil {
		return output{}, err
	}
	updates, err := strictList[contactUpdateIn](in.Updates, "updates", "")
	if err != nil {
		return output{}, err
	}
	switch action {
	case "create":
		if len(contacts) == 0 {
			return output{}, userErrorf("contacts parameter is required for 'create' action.")
		}
		if len(contacts) > 200 {
			return output{}, userErrorf("Maximum 200 contacts can be created in a batch.")
		}
		var bodies []any
		for i := range contacts {
			body, err := buildPersonBody(&contacts[i])
			if err != nil {
				return output{}, err
			}
			if len(body.fields) > 0 {
				bodies = append(bodies, map[string]any{"contactPerson": body.fields})
			}
		}
		if len(bodies) == 0 {
			return output{}, userErrorf("No valid contact data provided.")
		}
		var resp struct {
			CreatedPeople []struct {
				Person jobj `json:"person"`
			} `json:"createdPeople"`
		}
		if err := t.c.do(ctx, http.MethodPost, t.c.people("people:batchCreateContacts", nil),
			map[string]any{"contacts": bodies, "readMask": defaultPersonFields}, &resp); err != nil {
			return output{}, err
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Batch Create Results for %s:\n\nCreated %d contacts:\n\n", t.email, len(resp.CreatedPeople))
		for _, c := range resp.CreatedPeople {
			b.WriteString(formatContact(c.Person, false) + "\n\n")
		}
		return textOut(b.String())
	case "update":
		if len(updates) == 0 {
			return output{}, userErrorf("updates parameter is required for 'update' action.")
		}
		if len(updates) > 200 {
			return output{}, userErrorf("Maximum 200 contacts can be updated in a batch.")
		}
		if in.Field == "" {
			return output{}, userErrorf("field parameter is required for batch 'update' action. " +
				"Must be one of: names, phoneNumbers, emailAddresses, organizations, " +
				"nicknames, urls, userDefined, relations, biographies, addresses, birthdays. " +
				"Use a single field per batch call to avoid unintentional data loss " +
				"from a union updateMask.")
		}
		valid := false
		for _, f := range batchFields {
			valid = valid || f == in.Field
		}
		if !valid {
			sorted := append([]string{}, batchFields...)
			sort.Strings(sorted)
			return output{}, userErrorf("Invalid field '%s'. Must be one of: %s.", in.Field, strings.Join(sorted, ", "))
		}
		names := make([]string, 0, len(updates))
		for _, u := range updates {
			if deref(u.ContactID) == "" {
				return output{}, userErrorf("Each update must include a contact_id.")
			}
			rn, err := peopleResource(*u.ContactID)
			if err != nil {
				return output{}, err
			}
			names = append(names, rn)
		}
		q := url.Values{"resourceNames": names, "personFields": {"metadata," + in.Field}}
		var got struct {
			Responses []struct {
				Person                map[string]any `json:"person"`
				RequestedResourceName *string        `json:"requestedResourceName"`
			} `json:"responses"`
		}
		if err := t.c.get(ctx, t.c.people("people:batchGet", q), &got); err != nil {
			return output{}, err
		}
		current := map[string]map[string]any{}
		misses := map[string]string{}
		for _, r := range got.Responses {
			rn, _ := r.Person["resourceName"].(string)
			requested := rn
			if r.RequestedResourceName != nil {
				requested = *r.RequestedResourceName
			}
			if etag, _ := r.Person["etag"].(string); rn != "" && etag != "" {
				current[rn] = r.Person
				if requested != rn {
					misses[requested] = "resolves to " + rn
				}
			}
		}
		contactsMap := map[string]any{}
		var skipped []string
		for i, rn := range names {
			person := current[rn]
			if person == nil {
				reason := misses[rn]
				if reason == "" {
					reason = "not found"
				}
				skipped = append(skipped, rn+": "+reason)
				continue
			}
			body, err := buildPersonBody(&updates[i].contactIn)
			if err != nil {
				return output{}, err
			}
			value, ok := body.fields[in.Field]
			if !ok {
				skipped = append(skipped, rn+": no "+in.Field+" in the update")
				continue
			}
			if in.Field == "names" {
				merged, err := mergeNames(toEntries(person["names"]), toEntries(value))
				if err != nil {
					return output{}, err
				}
				value = merged
			}
			contactsMap[rn] = map[string]any{"etag": person["etag"], in.Field: value}
		}
		var report strings.Builder
		fmt.Fprintf(&report, "Skipped %d contacts:\n", len(skipped))
		for _, s := range skipped {
			report.WriteString("  " + s + "\n")
		}
		if len(contactsMap) == 0 {
			return output{}, userErrorf("No valid update data provided.\n%s", report.String())
		}
		var resp struct {
			UpdateResult json.RawMessage `json:"updateResult"`
		}
		if err := t.c.do(ctx, http.MethodPost, t.c.people("people:batchUpdateContacts", nil),
			map[string]any{"contacts": contactsMap, "updateMask": in.Field, "readMask": defaultPersonFields}, &resp); err != nil {
			return output{}, err
		}
		keys := orderedKeys(resp.UpdateResult)
		var results map[string]struct {
			Person jobj `json:"person"`
		}
		_ = json.Unmarshal(resp.UpdateResult, &results)
		var b strings.Builder
		fmt.Fprintf(&b, "Batch Update Results for %s:\n\nUpdated %d contacts:\n\n", t.email, len(keys))
		for _, k := range keys {
			b.WriteString(formatContact(results[k].Person, false) + "\n\n")
		}
		if len(skipped) > 0 {
			b.WriteString(report.String())
		}
		return textOut(b.String())
	}
	if len(in.ContactIDs) == 0 {
		return output{}, userErrorf("contact_ids parameter is required for 'delete' action.")
	}
	if len(in.ContactIDs) > 500 {
		return output{}, userErrorf("Maximum 500 contacts can be deleted in a batch.")
	}
	names := make([]string, 0, len(in.ContactIDs))
	for _, id := range in.ContactIDs {
		rn, err := peopleResource(id)
		if err != nil {
			return output{}, err
		}
		names = append(names, rn)
	}
	if err := t.c.do(ctx, http.MethodPost, t.c.people("people:batchDeleteContacts", nil), map[string]any{"resourceNames": names}, nil); err != nil {
		return output{}, err
	}
	return textOut(fmt.Sprintf("Batch deleted %d contacts for %s.", len(in.ContactIDs), t.email))
}

func manageContactGroup(ctx context.Context, t *toolCall, raw json.RawMessage) (output, error) {
	var in struct {
		Action           string   `json:"action"`
		GroupID          string   `json:"group_id"`
		Name             string   `json:"name"`
		DeleteContacts   bool     `json:"delete_contacts"`
		AddContactIDs    []string `json:"add_contact_ids"`
		RemoveContactIDs []string `json:"remove_contact_ids"`
	}
	if err := decode(raw, &in); err != nil {
		return output{}, err
	}
	action := strings.ToLower(strings.TrimSpace(in.Action))
	switch action {
	case "create", "update", "delete", "modify_members":
	default:
		return output{}, userErrorf("Invalid action '%s'. Must be 'create', 'update', 'delete', or 'modify_members'.", action)
	}
	if action == "create" {
		if in.Name == "" {
			return output{}, userErrorf("name is required for 'create' action.")
		}
		var g jobj
		if err := t.c.do(ctx, http.MethodPost, t.c.people("contactGroups", nil), map[string]any{"contactGroup": map[string]string{"name": in.Name}}, &g); err != nil {
			return output{}, err
		}
		return textOut(fmt.Sprintf("Contact Group Created for %s:\n\nName: %s\nID: %s\nType: %s\n", t.email, g.s("name", in.Name),
			strings.ReplaceAll(g.s("resourceName", ""), "contactGroups/", ""), g.s("groupType", "USER_CONTACT_GROUP")))
	}
	if in.GroupID == "" {
		return output{}, userErrorf("group_id is required for '%s' action.", action)
	}
	rn, err := groupResource(in.GroupID)
	if err != nil {
		return output{}, err
	}
	switch action {
	case "update":
		if in.Name == "" {
			return output{}, userErrorf("name is required for 'update' action.")
		}
		var g jobj
		if err := t.c.do(ctx, http.MethodPut, t.c.people(rn, nil), map[string]any{"contactGroup": map[string]string{"name": in.Name}}, &g); err != nil {
			return output{}, err
		}
		return textOut(fmt.Sprintf("Contact Group Updated for %s:\n\nName: %s\nID: %s\n", t.email, g.s("name", in.Name), in.GroupID))
	case "delete":
		q := url.Values{"deleteContacts": {strconv.FormatBool(in.DeleteContacts)}}
		if err := t.c.do(ctx, http.MethodDelete, t.c.people(rn, q), nil, nil); err != nil {
			return output{}, err
		}
		text := fmt.Sprintf("Contact group %s has been deleted for %s.", in.GroupID, t.email)
		if in.DeleteContacts {
			text += " Contacts in the group were also deleted."
		} else {
			text += " Contacts in the group were preserved."
		}
		return textOut(text)
	}
	if len(in.AddContactIDs) == 0 && len(in.RemoveContactIDs) == 0 {
		return output{}, userErrorf("At least one of add_contact_ids or remove_contact_ids must be provided.")
	}
	body := map[string]any{}
	resolve := func(ids []string) ([]string, error) {
		out := make([]string, 0, len(ids))
		for _, id := range ids {
			r, err := peopleResource(id)
			if err != nil {
				return nil, err
			}
			out = append(out, r)
		}
		return out, nil
	}
	if len(in.AddContactIDs) > 0 {
		if body["resourceNamesToAdd"], err = resolve(in.AddContactIDs); err != nil {
			return output{}, err
		}
	}
	if len(in.RemoveContactIDs) > 0 {
		if body["resourceNamesToRemove"], err = resolve(in.RemoveContactIDs); err != nil {
			return output{}, err
		}
	}
	var resp struct {
		NotFound     []string `json:"notFoundResourceNames"`
		CannotRemove []string `json:"canNotRemoveLastContactGroupResourceNames"`
	}
	if err := t.c.do(ctx, http.MethodPost, t.c.people(rn+"/members:modify", nil), body, &resp); err != nil {
		return output{}, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Contact Group Members Modified for %s:\n\nGroup: %s\n", t.email, in.GroupID)
	if len(in.AddContactIDs) > 0 {
		fmt.Fprintf(&b, "Added: %d contacts\n", len(in.AddContactIDs))
	}
	if len(in.RemoveContactIDs) > 0 {
		fmt.Fprintf(&b, "Removed: %d contacts\n", len(in.RemoveContactIDs))
	}
	if len(resp.NotFound) > 0 {
		fmt.Fprintf(&b, "\nNot found: %s\n", strings.Join(resp.NotFound, ", "))
	}
	if len(resp.CannotRemove) > 0 {
		fmt.Fprintf(&b, "\nCannot remove (last group): %s\n", strings.Join(resp.CannotRemove, ", "))
	}
	return textOut(b.String())
}
