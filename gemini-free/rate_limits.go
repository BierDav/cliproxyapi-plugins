package main

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

var (
	quotaMetricPattern = regexp.MustCompile(`^(aiplatform|generativelanguage)\.googleapis\.com/[a-z][a-z0-9_]{0,127}$`)
	quotaIDPattern     = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,127}$`)
)

func googleRateLimit(step string, headers http.Header, body []byte, now time.Time) *googleError {
	delay := retryAfterHeader(headers.Get("Retry-After"), now)
	reason := safeReason(body)
	response := gjson.GetBytes(body, "error")
	if !response.Exists() {
		response = gjson.GetBytes(body, "0.error")
	}
	if response.Get("status").String() == "RESOURCE_EXHAUSTED" {
		reason = "RESOURCE_EXHAUSTED"
	}
	var quota string
	for _, detail := range response.Get("details").Array() {
		var retry string
		switch detail.Get("@type").String() {
		case "type.googleapis.com/google.rpc.RetryInfo":
			retry = detail.Get("retryDelay").String()
		case "type.googleapis.com/google.rpc.QuotaFailure":
			for _, violation := range detail.Get("violations").Array() {
				if name := googleQuotaName(violation.Get("quotaMetric").String(), violation.Get("quotaId").String()); name != "" {
					quota = name
					break
				}
			}
		case "type.googleapis.com/google.rpc.ErrorInfo":
			retry = detail.Get("metadata.quotaResetDelay").String()
			if quota == "" {
				quota = googleQuotaName(detail.Get("metadata.quota_metric").String(), detail.Get("metadata.quota_limit").String())
			}
		}
		if duration, err := time.ParseDuration(strings.TrimSpace(retry)); err == nil {
			delay = max(delay, duration)
		}
	}
	if quota != "" {
		reason = "quota " + quota
	}
	seconds := int(delay / time.Second)
	if delay%time.Second > 0 {
		seconds++
	}
	return &googleError{status: http.StatusTooManyRequests, step: step, reason: reason, retryAfterSeconds: seconds}
}

// Copy quota identifiers from known Google services, without forwarding error
// text, quota subjects or dimensions that can identify the credential.
func googleQuotaName(metric, id string) string {
	if !quotaMetricPattern.MatchString(metric) {
		return ""
	}
	if quotaIDPattern.MatchString(id) {
		return metric + " / " + id
	}
	return metric
}

func retryAfterHeader(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseUint(value, 10, 32); err == nil {
		return time.Duration(seconds) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil {
		return max(0, date.Sub(now))
	}
	return 0
}

func (p *providerPlugin) readGoogleRejection(ctx context.Context, streamID string) []byte {
	const maxErrorBytes = 8 << 10
	var body []byte
	for {
		part, err := p.host.ReadStream(ctx, streamID)
		if err != nil || part.Error != "" || len(body)+len(part.Payload) > maxErrorBytes {
			return nil
		}
		body = append(body, part.Payload...)
		if part.Done || json.Valid(body) {
			return body
		}
		if len(part.Payload) == 0 {
			return nil
		}
	}
}
