package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/BierDav/cliproxyapi-plugins/framework"
)

// account is an mcp-sentry credential.
type account struct {
	Type string `json:"type"`
	// URL is the server's origin.
	URL   string `json:"url"`
	Token string `json:"token"`
	// Name is an optional short name to select the account with.
	Name     string `json:"name,omitempty"`
	User     string `json:"user,omitempty"`
	UserID   string `json:"user_id,omitempty"`
	LinkedAt string `json:"linked_at,omitempty"`
}

func (a account) host() string {
	if u, err := url.Parse(a.URL); err == nil && u.Host != "" {
		return u.Host
	}
	return a.URL
}

// fullName identifies the account among all linked ones.
func (a account) fullName() string { return a.host() + "/" + a.User }

// handles returns what tools call each account: its name, or its full name
// without a name or when another account has the same.
func handles(accounts []account) []string {
	count := map[string]int{}
	for _, a := range accounts {
		count[strings.ToLower(a.Name)]++
	}
	out := make([]string, len(accounts))
	for i, a := range accounts {
		if out[i] = a.Name; a.Name == "" || count[strings.ToLower(a.Name)] > 1 {
			out[i] = a.fullName()
		}
	}
	return out
}

func (a account) client() *client { return &client{base: a.URL, token: a.Token} }

var errNotLinked = errors.New("no Sentry account is linked: add one in the dashboard (Sentry sign-in)")

func linkedAccounts() ([]account, error) {
	stored, _, err := framework.Accounts[account](host(), providerKey)
	if err != nil {
		return nil, fmt.Errorf("read the linked Sentry accounts: %w", err)
	}
	var out []account
	for _, a := range stored {
		if a.Data.URL != "" && a.Data.Token != "" {
			out = append(out, a.Data)
		}
	}
	if len(out) == 0 {
		return nil, errNotLinked
	}
	return out, nil
}

// pickAccount selects the account a tool call is about: by its name, its
// host/user, or its host or user when only one account has it. siteURL, when
// set, is the server of a Sentry link in the arguments; only its accounts
// qualify, so a token is never tried on another server's data.
func pickAccount(selector, siteURL string) (account, error) {
	all, err := linkedAccounts()
	if err != nil {
		return account{}, err
	}
	candidates := all
	if siteURL != "" {
		candidates = nil
		for _, a := range all {
			if hostOf(a.URL) == hostOf(siteURL) {
				candidates = append(candidates, a)
			}
		}
		if len(candidates) == 0 {
			return account{}, fmt.Errorf("no account is linked for %s; linked accounts: %s", siteURL, strings.Join(handles(all), ", "))
		}
	}
	selector = strings.TrimSpace(selector)
	if selector == "" {
		if len(candidates) == 1 {
			return candidates[0], nil
		}
		return account{}, fmt.Errorf("several Sentry accounts are linked; set account to one of: %s", strings.Join(handles(candidates), ", "))
	}
	for _, key := range []func(account) string{
		func(a account) string { return a.Name },
		account.fullName,
		account.host,
		func(a account) string { return a.User },
	} {
		var matches []account
		for _, a := range candidates {
			if strings.EqualFold(key(a), selector) {
				matches = append(matches, a)
			}
		}
		if len(matches) == 1 {
			return matches[0], nil
		}
		if len(matches) > 1 {
			names := make([]string, len(matches))
			for i, a := range matches {
				names[i] = a.fullName()
			}
			return account{}, fmt.Errorf("%q matches several Sentry accounts; set account to one of: %s", selector, strings.Join(names, ", "))
		}
	}
	return account{}, fmt.Errorf("no Sentry account %q; set account to one of: %s", selector, strings.Join(handles(candidates), ", "))
}

func hostOf(raw string) string {
	if u, err := url.Parse(raw); err == nil {
		return strings.ToLower(u.Host)
	}
	return raw
}

type organization struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// organizations lists the organizations the token can access. sentry.io keeps
// them per region, so there every region of the user is asked.
func (c *client) organizations(ctx context.Context) ([]organization, error) {
	bases := []string{c.base}
	if c.base == saasURL {
		var resp struct {
			Regions []struct {
				URL string `json:"url"`
			} `json:"regions"`
		}
		if _, err := c.get(ctx, &resp, nil, "users", "me", "regions"); err == nil {
			var regions []string
			for _, r := range resp.Regions {
				if u, err := url.Parse(r.URL); err == nil && u.Scheme == "https" && isSaaS(u.Hostname()) {
					regions = append(regions, "https://"+u.Host)
				}
			}
			if len(regions) > 0 {
				bases = regions
			}
		}
	}
	var out []organization
	seen := map[string]bool{}
	for _, base := range bases {
		region := &client{base: base, token: c.token}
		query := url.Values{"per_page": {"100"}}
		for range 10 {
			var orgs []organization
			next, err := region.get(ctx, &orgs, query, "organizations")
			if err != nil {
				return nil, err
			}
			for _, o := range orgs {
				if !seen[o.Slug] {
					seen[o.Slug] = true
					out = append(out, o)
				}
			}
			if next.Next == "" {
				break
			}
			query.Set("cursor", next.Next)
		}
	}
	return out, nil
}

// scope is the account and organization of a tool call.
type scope struct {
	*client
	account account
	org     string
}

// link is what a Sentry URL points at.
type link struct {
	site, org, issue, event string
}

var issueLink = regexp.MustCompile(`/issues/([^/]+)(?:/events/([^/]+))?`)
var orgLink = regexp.MustCompile(`^/organizations/([^/]+)/`)

// parseLink reads an issue URL: /organizations/<org>/issues/<id>/ or, on
// organization subdomains of sentry.io, /issues/<id>/, optionally followed by
// events/<event>/.
func parseLink(raw string) (link, error) {
	site, err := normalizeSite(raw)
	if err != nil {
		return link{}, err
	}
	u, err := url.Parse(raw)
	if err != nil {
		return link{}, err
	}
	l := link{site: site}
	if m := orgLink.FindStringSubmatch(u.Path); m != nil {
		l.org = m[1]
	} else if sub, ok := strings.CutSuffix(strings.ToLower(u.Hostname()), ".sentry.io"); ok && sub != "us" && sub != "de" && sub != "www" {
		l.org = sub
	}
	m := issueLink.FindStringSubmatch(u.Path)
	if m == nil {
		return link{}, fmt.Errorf("%s is not the link of a Sentry issue", clip(raw, 200))
	}
	l.issue, l.event = m[1], m[2]
	return l, nil
}

// resolve picks the account and organization of a tool call.
func resolve(ctx context.Context, selector, org, siteURL string) (scope, error) {
	a, err := pickAccount(selector, siteURL)
	if err != nil {
		return scope{}, err
	}
	s := scope{client: a.client(), account: a, org: strings.TrimSpace(org)}
	if s.org != "" {
		return s, nil
	}
	orgs, err := s.organizations(ctx)
	if err != nil {
		return scope{}, err
	}
	if len(orgs) == 1 {
		s.org = orgs[0].Slug
		return s, nil
	}
	if len(orgs) == 0 {
		return scope{}, fmt.Errorf("the Sentry account %s belongs to no organization", a.fullName())
	}
	slugs := make([]string, len(orgs))
	for i, o := range orgs {
		slugs[i] = o.Slug
	}
	return scope{}, fmt.Errorf("the Sentry account %s has several organizations; set organization to one of: %s", a.fullName(), strings.Join(slugs, ", "))
}

// resolveIssue resolves an issue reference: a numeric ID, a short ID such as
// BACKEND-1A, or the issue's URL.
func resolveIssue(ctx context.Context, selector, org, ref string) (s scope, issue, event string, err error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return scope{}, "", "", errors.New("issue is required: a numeric ID, a short ID such as BACKEND-1A, or the issue's URL")
	}
	l := link{issue: ref}
	if strings.Contains(ref, "://") {
		if l, err = parseLink(ref); err != nil {
			return scope{}, "", "", err
		}
		if l.org != "" {
			org = l.org
		}
	}
	s, err = resolve(ctx, selector, org, l.site)
	return s, l.issue, l.event, err
}
