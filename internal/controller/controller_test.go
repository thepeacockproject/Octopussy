package controller

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// The game overwrites the last byte of an array response to drop its closing
// bracket, so nothing may follow the JSON value.
func TestWriteJSONHasNoTrailingBytes(t *testing.T) {
	cases := map[string]struct {
		value any
		want  string
	}{
		"array":       {[]map[string]int{{"a": 1}, {"b": 2}}, `[{"a":1},{"b":2}]`},
		"empty array": {[]string{}, `[]`},
		"object":      {map[string]bool{"ok": true}, `{"ok":true}`},
		"scalar":      {0, `0`},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			(&Controller{}).WriteJSON(rr, http.StatusOK, tc.value)

			if got := rr.Body.String(); got != tc.want {
				t.Errorf("body = %q, want %q", got, tc.want)
			}
			if ct := rr.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", ct)
			}
		})
	}
}
