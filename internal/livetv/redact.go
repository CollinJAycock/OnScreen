package livetv

import (
	"errors"
	"net/url"
	"strings"
)

// RedactURLError returns err with the URL of the *url.Error in its chain cut
// to scheme://host in the message. An IPTV stream or playlist URL commonly
// carries the provider account in its path or query (Xtream-style
// /live/USER/PASS/123.ts, get.php?username=…&password=…), and net/http's
// *url.Error keeps both — it masks only a userinfo password. The chain is
// kept (errors.Is / errors.As still see every wrapped error); only the text
// changes. nil and errors without a URL come back unchanged.
func RedactURLError(err error) error {
	var ue *url.Error
	if err == nil || !errors.As(err, &ue) || ue.URL == "" {
		return err
	}
	short := urlSchemeHost(ue.URL)
	if short == ue.URL {
		return err
	}
	return &redactedURLError{msg: strings.ReplaceAll(err.Error(), ue.URL, short), err: err}
}

// urlSchemeHost is raw cut to scheme://host, or a placeholder when raw
// doesn't parse to one (an unparseable URL is still reported, never echoed).
func urlSchemeHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "<url>"
	}
	return u.Scheme + "://" + u.Host
}

type redactedURLError struct {
	msg string
	err error
}

func (e *redactedURLError) Error() string { return e.msg }
func (e *redactedURLError) Unwrap() error { return e.err }
