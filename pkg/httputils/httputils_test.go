package httputils

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

func Test__AcceptsGzip(t *testing.T) {
	cases := map[string]bool{
		"":                         false,
		"identity":                 false,
		"br, zstd":                 false,
		"gzip":                     true,
		"GZIP":                     true,
		"deflate, gzip, br, zstd":  true,
		" gzip ;q=0.5":             true,
		"gzip;q=0":                 false,
		"gzip; q=0.000":            false,
		"gzip;level=1;q=0, br":     false,
		"x-gzip, deflate;q=0.5":    false,
		"deflate;q=0, gzip;q=1.0":  true,
		"gzip;q=not-a-number":      true,
		"gzip;quality=0":           true,
		"compress, gzip;q=0.1, br": true,
	}

	for value, expected := range cases {
		header := http.Header{}
		if value != "" {
			header.Set("Accept-Encoding", value)
		}

		assert.Equal(t, expected, AcceptsGzip(header), "Accept-Encoding: %q", value)
	}

	t.Run("several header lines", func(t *testing.T) {
		header := http.Header{}
		header.Add("Accept-Encoding", "br")
		header.Add("Accept-Encoding", "gzip")
		assert.True(t, AcceptsGzip(header))
	})
}
