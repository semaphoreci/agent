package httputils

import (
	"net/http"
	"strconv"
	"strings"
)

func IsSuccessfulCode(code int) bool {
	return code >= 200 && code < 300
}

// AcceptsGzip reports whether an Accept-Encoding header lists gzip with a
// non-zero quality. Servers send it in responses to say they read gzip
// request bodies (RFC 7694); clients send it in requests.
func AcceptsGzip(header http.Header) bool {
	for _, value := range header.Values("Accept-Encoding") {
		for _, coding := range strings.Split(value, ",") {
			name, params, _ := strings.Cut(coding, ";")
			if strings.EqualFold(strings.TrimSpace(name), "gzip") && !zeroQuality(params) {
				return true
			}
		}
	}

	return false
}

func zeroQuality(params string) bool {
	for _, param := range strings.Split(params, ";") {
		key, value, found := strings.Cut(strings.TrimSpace(param), "=")
		if found && strings.EqualFold(strings.TrimSpace(key), "q") {
			q, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			return err == nil && q == 0
		}
	}

	return false
}
