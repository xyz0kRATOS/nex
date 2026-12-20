package config

import (
	"strings"
	"testing"
)

func TestRedactChannelSecrets(t *testing.T) {
	c := Default()
	c.Server.Alerts.Channels = map[string]ChannelConfig{
		"ops": {Type: ChannelSlack, URL: "https://hooks.slack.com/services/T/B/x"},
	}
	out, err := c.YAML()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "hooks.slack.com") {
		t.Fatalf("webhook URL leaked:\n%s", out)
	}
	if c.Server.Alerts.Channels["ops"].URL == RedactedValue {
		t.Fatal("redaction modified the caller's map")
	}
}

func TestChannelValidate(t *testing.T) {
	ok := []ChannelConfig{
		{Type: ChannelSlack, URL: "https://hooks.slack.com/x"},
		{Type: ChannelPagerDuty, RoutingKey: "abc"},
		{Type: ChannelEmail, SMTPHost: "smtp.example.com", From: "a@example.com", To: []string{"b@example.com"}},
		{Type: ChannelWebhook, URL: "http://10.0.0.1:9000/hook", Secret: "s"},
	}
	for _, c := range ok {
		if err := c.Validate(); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
	bad := map[string]ChannelConfig{
		"type":      {Type: "sms"},
		"no url":    {Type: ChannelDiscord},
		"scheme":    {Type: ChannelTeams, URL: "file:///etc/passwd"},
		"creds":     {Type: ChannelWebhook, URL: "https://u:p@example.com"},
		"no key":    {Type: ChannelPagerDuty},
		"email to":  {Type: ChannelEmail, SMTPHost: "h", From: "a@example.com"},
		"email tls": {Type: ChannelEmail, SMTPHost: "h", From: "a@example.com", To: []string{"b@example.com"}, SMTPTLS: "ssl"},
		"crlf":      {Type: ChannelEmail, SMTPHost: "h\r\nRCPT", From: "a@example.com", To: []string{"b@example.com"}},
	}
	for name, c := range bad {
		if c.Validate() == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
	if ValidChannelName("bad name") || !ValidChannelName("ops-slack.1") {
		t.Error("ValidChannelName")
	}
}
