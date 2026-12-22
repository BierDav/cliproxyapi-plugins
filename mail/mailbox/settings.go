package mailbox

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Signatures and vacation responses exist on JMAP (Identity signatures,
// VacationResponse); plain IMAP has neither.

const jmapVacation = "urn:ietf:params:jmap:vacationresponse"

func (c *call) jmap(ctx context.Context, alias, feature string) (*jmapProvider, error) {
	p, err := c.provider(ctx, alias)
	if err != nil {
		return nil, err
	}
	j, ok := p.(*jmapProvider)
	if !ok {
		return nil, refusalf("%s accounts don't support %s.", strings.ToUpper(p.kind()), feature)
	}
	return j, nil
}

type jmapSignatureIdentity struct {
	ID            string `json:"id"`
	Email         string `json:"email"`
	TextSignature string `json:"textSignature"`
	HTMLSignature string `json:"htmlSignature"`
}

func (j *jmapProvider) primaryIdentity(ctx context.Context) (jmapSignatureIdentity, error) {
	acc, err := j.accountID(ctx)
	if err != nil {
		return jmapSignatureIdentity{}, err
	}
	res, err := j.call(ctx, []any{"Identity/get", map[string]any{"accountId": acc}, "0"})
	if err != nil {
		return jmapSignatureIdentity{}, err
	}
	list, err := decodeList[jmapSignatureIdentity](res["0"])
	if err != nil {
		return jmapSignatureIdentity{}, err
	}
	for _, i := range list {
		if strings.EqualFold(i.Email, j.acc.Email) {
			return i, nil
		}
	}
	if len(list) > 0 {
		return list[0], nil
	}
	return jmapSignatureIdentity{}, fmt.Errorf("No primary send-as address found")
}

var getSignatureTool = tool{
	name: "get_signature", description: "Get the email signature of the account's primary identity (JMAP only)",
	props: map[string]any{"account": accountProp}, required: []string{"account"}, annotations: annRead,
	run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
		var in struct{ Account string }
		if err := c.decode(&in); err != nil {
			return nil, err
		}
		j, err := c.jmap(ctx, in.Account, "signatures")
		if err != nil {
			return nil, err
		}
		id, err := j.primaryIdentity(ctx)
		if err != nil {
			return nil, err
		}
		switch {
		case id.HTMLSignature != "":
			return textOut(c.fence.body(id.HTMLSignature, true)), nil
		case id.TextSignature != "":
			return textOut(c.fence.content(id.TextSignature, false)), nil
		}
		return textOut(c.fence.content("(no signature set)", false)), nil
	},
}

var setSignatureTool = tool{
	name: "set_signature", description: "Update the email signature of the account's primary identity (JMAP only)",
	props: map[string]any{"account": accountProp, "signature": sProp("HTML signature content")}, required: []string{"account", "signature"}, annotations: annSettings,
	run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
		var in struct{ Account, Signature string }
		if err := c.decode(&in); err != nil {
			return nil, err
		}
		j, err := c.jmap(ctx, in.Account, "signatures")
		if err != nil {
			return nil, err
		}
		id, err := j.primaryIdentity(ctx)
		if err != nil {
			return nil, err
		}
		acc, err := j.accountID(ctx)
		if err != nil {
			return nil, err
		}
		text, _ := htmlToVisibleText(in.Signature)
		res, err := j.call(ctx, []any{"Identity/set", map[string]any{"accountId": acc,
			"update": map[string]any{id.ID: map[string]any{"htmlSignature": in.Signature, "textSignature": text}}}, "0"})
		if err != nil {
			return nil, err
		}
		if _, err := setResult(res["0"]); err != nil {
			return nil, err
		}
		return textOut("Signature updated."), nil
	},
}

type vacationResponse struct {
	IsEnabled bool    `json:"isEnabled"`
	FromDate  *string `json:"fromDate"`
	ToDate    *string `json:"toDate"`
	Subject   *string `json:"subject"`
	TextBody  *string `json:"textBody"`
	HTMLBody  *string `json:"htmlBody"`
}

var getVacationTool = tool{
	name: "get_vacation", description: "Get vacation auto-reply settings (JMAP only)",
	props: map[string]any{"account": accountProp}, required: []string{"account"}, annotations: annRead,
	run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
		var in struct{ Account string }
		if err := c.decode(&in); err != nil {
			return nil, err
		}
		j, err := c.jmap(ctx, in.Account, "vacation")
		if err != nil {
			return nil, err
		}
		acc, err := j.accountID(ctx)
		if err != nil {
			return nil, err
		}
		res, err := j.callWith(ctx, []string{jmapVacation}, []any{"VacationResponse/get", map[string]any{"accountId": acc, "ids": []string{"singleton"}}, "0"})
		if err != nil {
			return nil, err
		}
		list, err := decodeList[vacationResponse](res["0"])
		if err != nil {
			return nil, err
		}
		var v vacationResponse
		if len(list) > 0 {
			v = list[0]
		}
		status := "disabled"
		if v.IsEnabled {
			status = "enabled"
		}
		lines := []string{"**Status:** " + status}
		if v.FromDate != nil {
			lines = append(lines, "**From:** "+*v.FromDate)
		}
		if v.ToDate != nil {
			lines = append(lines, "**Until:** "+*v.ToDate)
		}
		if v.Subject != nil && *v.Subject != "" {
			lines = append(lines, "**Subject:** "+c.fence.subject(*v.Subject))
		}
		if v.HTMLBody != nil && *v.HTMLBody != "" {
			lines = append(lines, "**Body:** "+c.fence.body(*v.HTMLBody, true))
		} else if v.TextBody != nil && *v.TextBody != "" {
			lines = append(lines, "**Body:** "+c.fence.content(*v.TextBody, false))
		}
		return textOut(strings.Join(lines, "\n")), nil
	},
}

var setVacationTool = tool{
	name: "set_vacation", description: "Configure vacation auto-reply (JMAP only)",
	props: map[string]any{"account": accountProp, "enabled": bProp("Enable or disable auto-reply"),
		"subject": sProp("Auto-reply subject"), "body": sProp("Auto-reply body (HTML)"),
		"start_time": sProp("Start date (ISO format, e.g. '2026-03-10')"), "end_time": sProp("End date (ISO format, e.g. '2026-03-20')"),
		"contacts_only": bProp("Only reply to contacts (not supported by JMAP; must be false)"),
		"domain_only":   bProp("Only reply to same domain (not supported by JMAP; must be false)")},
	required: []string{"account", "enabled"}, annotations: annSettings,
	run: func(ctx context.Context, c *call) ([]mcp.Content, error) {
		var in struct {
			Account       string
			Enabled       bool
			Subject, Body string
			StartTime     string `json:"start_time"`
			EndTime       string `json:"end_time"`
			ContactsOnly  bool   `json:"contacts_only"`
			DomainOnly    bool   `json:"domain_only"`
		}
		if err := c.decode(&in); err != nil {
			return nil, err
		}
		if in.ContactsOnly || in.DomainOnly {
			return nil, refusal("JMAP vacation responses cannot be limited to contacts or to the account's domain.")
		}
		j, err := c.jmap(ctx, in.Account, "vacation")
		if err != nil {
			return nil, err
		}
		acc, err := j.accountID(ctx)
		if err != nil {
			return nil, err
		}
		patch := map[string]any{"isEnabled": in.Enabled}
		if in.Subject != "" {
			patch["subject"] = in.Subject
		}
		if in.Body != "" {
			text, _ := htmlToVisibleText(in.Body)
			patch["htmlBody"], patch["textBody"] = in.Body, text
		}
		for key, value := range map[string]string{"fromDate": in.StartTime, "toDate": in.EndTime} {
			if value == "" {
				continue
			}
			t, err := parseTimestamp(value)
			if err != nil {
				return nil, fmt.Errorf("Invalid %s: %s", key, value)
			}
			patch[key] = t.UTC().Format(time.RFC3339)
		}
		res, err := j.callWith(ctx, []string{jmapVacation}, []any{"VacationResponse/set", map[string]any{"accountId": acc,
			"update": map[string]any{"singleton": patch}}, "0"})
		if err != nil {
			return nil, err
		}
		if _, err := setResult(res["0"]); err != nil {
			return nil, err
		}
		state := "disabled"
		if in.Enabled {
			state = "enabled"
		}
		return textOut("Vacation auto-reply " + state + "."), nil
	},
}
