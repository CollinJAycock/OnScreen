package livetv

import (
	"errors"
	"fmt"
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
//
// The url.Error's text is rebuilt from its parts (Op, scheme://host, Err) in
// url.Error's own format, never found by searching the message for the raw
// URL: url.Error prints the URL with %q, so one whose query holds a quote, a
// backslash or a control character appears escaped, a raw search misses it,
// and the whole URL was logged and stored as it was.
func RedactURLError(err error) error {
	var ue *url.Error
	if err == nil || !errors.As(err, &ue) || ue.URL == "" {
		return err
	}
	short := urlSchemeHost(ue.URL)
	// Err is redacted too, in case it is itself a URL error (a redirect).
	inner := fmt.Sprintf("%s %q: %s", ue.Op, short, RedactURLError(ue.Err))
	msg := err.Error()
	if full := ue.Error(); strings.Contains(msg, full) {
		// Keep the wrappers' context ("m3u open stream: …").
		msg = strings.ReplaceAll(msg, full, inner)
	} else {
		// A wrapper reworded the url.Error's text, so its URL can't be
		// located in the message: report only what was rebuilt.
		msg = inner
	}
	// A wrapper may also have printed the URL itself.
	msg = strings.ReplaceAll(msg, ue.URL, short)
	return &redactedURLError{msg: msg, err: err}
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
