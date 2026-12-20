package config

import (
	"errors"
	"fmt"
	"net/mail"
	"net/url"
	"regexp"
	"strings"
)

var channelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

// ValidChannelName reports whether s can name a channel (letters, digits,
// "_", "." and "-", at most 64 characters).
func ValidChannelName(s string) bool { return channelName.MatchString(s) }

// Validate checks a channel's settings for its type.
func (c ChannelConfig) Validate() error {
	var errs []error
	needURL := func() {
		if c.URL == "" {
			errs = append(errs, errors.New("url: required"))
		}
	}
	switch c.Type {
	case ChannelSlack, ChannelDiscord, ChannelTeams, ChannelWebhook:
		needURL()
	case ChannelPagerDuty:
		if c.RoutingKey == "" {
			errs = append(errs, errors.New("routing_key: required"))
		}
	case ChannelEmail:
		if c.SMTPHost == "" {
			errs = append(errs, errors.New("smtp_host: required"))
		}
		if c.SMTPPort < 0 || c.SMTPPort > 65535 {
			errs = append(errs, errors.New("smtp_port: must be between 0 and 65535"))
		}
		switch c.SMTPTLS {
		case "", "starttls", "tls", "none":
		default:
			errs = append(errs, fmt.Errorf("smtp_tls: must be starttls, tls or none (got %q)", c.SMTPTLS))
		}
		if _, err := mail.ParseAddress(c.From); err != nil {
			errs = append(errs, errors.New("from: a valid email address is required"))
		}
		if len(c.To) == 0 {
			errs = append(errs, errors.New("to: at least one recipient required"))
		}
		for _, to := range c.To {
			if _, err := mail.ParseAddress(to); err != nil {
				errs = append(errs, fmt.Errorf("to: %q is not a valid email address", to))
			}
		}
		if c.Username != "" && c.Password == "" {
			errs = append(errs, errors.New("password: required with username"))
		}
	default:
		errs = append(errs, fmt.Errorf("type: must be slack, discord, teams, pagerduty, email or webhook (got %q)", c.Type))
	}
	if c.URL != "" {
		if err := checkHTTPURL(c.URL); err != nil {
			errs = append(errs, fmt.Errorf("url: %w", err))
		}
	}
	for _, v := range []string{c.SMTPHost, c.Username, c.From} {
		if strings.ContainsAny(v, "\r\n") {
			errs = append(errs, errors.New("smtp settings must not contain line breaks"))
			break
		}
	}
	return errors.Join(errs...)
}

// checkHTTPURL accepts absolute http(s) URLs with a host.
func checkHTTPURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("must be an absolute http or https URL")
	}
	if u.User != nil {
		return errors.New("must not contain credentials")
	}
	return nil
}
