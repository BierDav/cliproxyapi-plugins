package hubmcp

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
)

// TestAccountsPerCall checks that every tool call reads the accounts again
// and that cached Google access tokens survive across calls but belong to
// one account.
func TestAccountsPerCall(t *testing.T) {
	g, srv := newFakeGoogle(t)
	g.people["people/c2"] = &googlePerson{ResourceName: "people/c2", Etag: "etag-2", Names: []personName{{DisplayName: "Ben"}}}
	good := GoogleAccount{Email: "me@example.com", RefreshToken: "refresh-1", ClientID: "client-id", ClientSecret: "client-secret"}
	relinked := GoogleAccount{Email: "me@example.com", RefreshToken: "refresh-2", ClientID: "client-id", ClientSecret: "client-secret"}

	var mu sync.Mutex
	var current Accounts
	var loadErr error
	set := func(a Accounts, err error) {
		mu.Lock()
		defer mu.Unlock()
		current, loadErr = a, err
	}
	h := newShared(func(context.Context) (Accounts, error) {
		mu.Lock()
		defer mu.Unlock()
		return current, loadErr
	}, Options{Now: (&fakeClock{t: testNow}).Now, GoogleTokenURL: srv.URL + "/token", PeopleBaseURL: srv.URL})
	get := func() error {
		_, _, err := h.contactsGetTool(context.Background(), nil, ContactsGetInput{ResourceName: "people/c2"})
		return err
	}

	if err := get(); err == nil || !strings.Contains(err.Error(), "no Google account") {
		t.Fatalf("unlinked err = %v", err)
	}
	set(Accounts{Google: []GoogleAccount{good}}, nil)
	for range 2 {
		if err := get(); err != nil {
			t.Fatal(err)
		}
	}
	if g.tokenCalls != 1 {
		t.Fatalf("token calls = %d, want 1 (cached across calls)", g.tokenCalls)
	}
	// A relinked account (new refresh token) never uses the old access token;
	// the fake rejects refresh-2.
	set(Accounts{Google: []GoogleAccount{relinked}}, nil)
	if err := get(); err == nil || !strings.Contains(err.Error(), "invalid_grant") {
		t.Fatalf("relinked err = %v", err)
	}
	set(Accounts{Google: []GoogleAccount{good}}, nil)
	if err := get(); err != nil || g.tokenCalls != 1 {
		t.Fatalf("err = %v, token calls = %d", err, g.tokenCalls)
	}
	set(Accounts{}, errors.New("host is down"))
	if err := get(); err == nil || !strings.Contains(err.Error(), "read the linked accounts: host is down") {
		t.Fatalf("load err = %v", err)
	}
}

// TestMailChangesEveryGoogleAccount checks that each linked Google account is
// its own mail_changes source.
func TestMailChangesEveryGoogleAccount(t *testing.T) {
	e := newMailEnv(t, "gmail")
	second := e.h.accounts.Google[0]
	second.Email = "Other@Example.com"
	e.h.accounts.Google = append(e.h.accounts.Google, second)
	out := e.call(t, "", 0)
	if len(out.Accounts) != 2 || out.Accounts[0].Account != "gmail:me@example.com" || out.Accounts[1].Account != "gmail:other@example.com" {
		t.Fatalf("accounts = %+v", out.Accounts)
	}
	for _, a := range out.Accounts {
		if a.Status != statusBaseline {
			t.Fatalf("accounts = %+v", out.Accounts)
		}
	}
}
