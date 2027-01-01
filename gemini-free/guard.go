package main

import (
	"fmt"
	"math"
	"net/http"
	"slices"
	"time"

	"github.com/tidwall/gjson"
)

// The credit guard lets a Vertex AI request through only while the account's
// Google Cloud credit is known to cover it. Google keeps serving an account
// whose credit is used up and charges its payment method, and its spend caps
// count cost before credits and start again every month, so neither stops a
// bill. Whenever the credit is unknown, the guard refuses the request.
const (
	// creditReserve is the share of the credit that is never spent. It absorbs
	// what the plugin cannot count: requests still running, and usage that was
	// neither reported nor remembered when the gateway restarted.
	creditReserve = 0.10
	// creditRefresh is how long a reading serves requests, and creditRetry how
	// long to wait after a failed one.
	creditRefresh = 5 * time.Minute
	creditRetry   = time.Minute
	// creditStale is the age at which Cloud Billing's last report no longer
	// counts. It normally reports several times a day.
	creditStale = 12 * time.Hour
	// billingLag is how far a report may trail the usage it covers. Google
	// says 2 to 8 hours are typical and a day or more is possible. Usage from
	// that time before a report is counted again, so the guard errs early.
	billingLag = 24 * time.Hour
	// trialMargin stops requests shortly before the free trial ends.
	trialMargin = time.Hour

	// Estimated cost per token of usage Cloud Billing has not reported yet, in
	// the account's currency. They are above Gemini 4 Neon's prices (December
	// 2026: about 2.70, 0.14 and 13.50 EUR per million).
	inputPrice  = 3.5 / 1e6
	cachedPrice = 0.2 / 1e6
	outputPrice = 16.0 / 1e6
	// maxInputTokens bounds the guess for a response without token counts.
	maxInputTokens = 1_048_576
)

// creditBlocked refuses a request that the account's credit may not cover.
// Its 429 makes the gateway skip the account for this model and try the next.
type creditBlocked struct {
	message string
	retry   time.Duration
}

func (e *creditBlocked) Error() string           { return e.message }
func (e *creditBlocked) StatusCode() int         { return http.StatusTooManyRequests }
func (e *creditBlocked) QuotaLimit() (int, bool) { return int(e.retry / time.Second), false }

// creditView is one reading of an account's credit. cost and net are nil until
// Cloud Billing has reported both budgets, and ends is zero when the free
// trial's start is unknown.
type creditView struct {
	cost, net *creditReport
	ends      time.Time
	open      bool
}

func (v creditView) ended(now time.Time) bool {
	return !v.open || (!v.ends.IsZero() && now.After(v.ends))
}

// left is the credit that remains according to Cloud Billing.
func (v creditView) left() float64 {
	return math.Max(0, v.cost.Budget-math.Max(0, v.cost.Cost-v.net.Cost))
}

// reported is when the older of both reports was published.
func (v creditView) reported() time.Time {
	if v.net.published.Before(v.cost.published) {
		return v.net.published
	}
	return v.cost.published
}

type creditUse struct {
	at   time.Time
	cost float64
}

// guardCredit returns an error unless the credit covers another request.
func (p *providerPlugin) guardCredit(cb string, c credential) error {
	state := p.credit(c.Vertex)
	state.guard.Lock()
	defer state.guard.Unlock()
	now := time.Now()
	p.mu.Lock()
	due := now.After(state.nextRead)
	p.mu.Unlock()
	if due {
		_, err := p.loadCredit(cb, c, state)
		p.mu.Lock()
		state.readErr = err
		if err != nil {
			state.nextRead = now.Add(creditRetry)
		}
		p.mu.Unlock()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return state.check(c.Email, now)
}

// check decides from the last reading. A failed read leaves the previous one
// in place, which counts until its reports are stale. Callers hold p.mu.
func (s *creditState) check(email string, now time.Time) error {
	block := func(retry time.Duration, format string, args ...any) error {
		return &creditBlocked{retry: retry, message: "Blocked to avoid Google Cloud charges: " + fmt.Sprintf(format, args...)}
	}
	v := s.view
	if v == nil {
		reason := "it has not been read yet"
		if s.readErr != nil {
			reason = s.readErr.Error()
		}
		return block(creditRetry, "the credit of %s is unknown (%s)", email, reason)
	}
	switch {
	case !v.open:
		return block(time.Hour, "the billing account of %s is closed", email)
	case v.ends.IsZero():
		return block(creditRefresh, "the end of %s's free trial is unknown", email)
	case now.After(v.ends.Add(-trialMargin)):
		return block(time.Hour, "the free trial of %s ends or ended on %s", email, v.ends.UTC().Format("2 Jan 2006"))
	case v.cost == nil || v.net == nil:
		return block(creditRefresh, "Google Cloud has not reported the credit of %s yet", email)
	case now.Sub(v.reported()) > creditStale:
		return block(creditRefresh, "Google Cloud last reported the credit of %s at %s", email, v.reported().UTC().Format("2 Jan 15:04 UTC"))
	}
	unreported := 0.0
	since := v.reported().Add(-billingLag)
	s.uses = slices.DeleteFunc(s.uses, func(use creditUse) bool { return use.at.Before(since) })
	for _, use := range s.uses {
		unreported += use.cost
	}
	if reserve := v.cost.Budget * creditReserve; v.left()-unreported <= reserve {
		return block(creditRefresh, "%s has %s of credit left and up to %s of it is used but not reported; the last %s is kept in reserve",
			email, money(v.left(), v.cost.Currency), money(unreported, v.cost.Currency), money(reserve, v.cost.Currency))
	}
	return nil
}

// recordUse adds the estimated cost of a Vertex AI response to the usage that
// Cloud Billing still has to report. Without token counts, as when a stream is
// cut off, it assumes the request's size in uncached tokens.
func (p *providerPlugin) recordUse(project string, usage gjson.Result, requestBytes int) {
	var cost float64
	if usage.Get("promptTokenCount").Exists() {
		cached := usage.Get("cachedContentTokenCount").Float()
		input := math.Max(0, usage.Get("promptTokenCount").Float()+usage.Get("toolUsePromptTokenCount").Float()-cached)
		output := usage.Get("candidatesTokenCount").Float() + usage.Get("thoughtsTokenCount").Float()
		cost = input*inputPrice + cached*cachedPrice + output*outputPrice
	} else {
		cost = math.Min(float64(requestBytes)/4, maxInputTokens) * inputPrice
	}
	state := p.credit(project)
	p.mu.Lock()
	defer p.mu.Unlock()
	state.uses = append(state.uses, creditUse{at: time.Now(), cost: cost})
}

// usageOf returns the token counts of a Gemini response or stream event.
func usageOf(data []byte) gjson.Result { return gjson.GetBytes(data, "usageMetadata") }
