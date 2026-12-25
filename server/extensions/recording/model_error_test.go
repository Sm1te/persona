package recordingext

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/nwverse/persona/server/extensions/recording/summarywriter"
)

// The host's code says what failed; the words of its message never do.
func TestModelErrorsGoByTheHostsCode(t *testing.T) {
	classes := []error{summarywriter.ErrModelUnavailable, summarywriter.ErrModelPaused, summarywriter.ErrModelRefused, summarywriter.ErrModelTimeout, summarywriter.ErrModelNoObject, summarywriter.ErrModelFailed}
	for _, tc := range []struct {
		status        int
		code, message string
		want          error
	}{
		{422, "model_refused", "declined", summarywriter.ErrModelRefused},
		{502, "timeout", "timed out", summarywriter.ErrModelTimeout},
		{502, "invalid_output", "not JSON", summarywriter.ErrModelNoObject},
		{503, "model_paused", "quota", summarywriter.ErrModelPaused},
		{503, "model_unavailable", "no model", summarywriter.ErrModelUnavailable},
		{503, "unsupported", "no such port", summarywriter.ErrModelUnavailable},
		{502, "model_failed", "connect: connection refused", summarywriter.ErrModelFailed},
		{500, "internal", "failed to connect: dial tcp: connection refused", summarywriter.ErrModelFailed},
		{500, "internal", "timeout: context deadline exceeded", summarywriter.ErrModelFailed},
		{500, "", "refused, paused, truncated, timeout", summarywriter.ErrModelFailed},
	} {
		m := modelHost(t, 5*time.Second, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(tc.status)
			_, _ = fmt.Fprintf(w, `{"error":%q,"message":%q}`, tc.code, tc.message)
		})
		_, err := m.CompleteJSON(t.Context(), purposeMeetingMinutes, "s", "u", 10)
		for _, class := range classes {
			if errors.Is(err, class) != (class == tc.want) {
				t.Errorf("%s %q: %v; is %v: %t", tc.code, tc.message, err, class, errors.Is(err, class))
			}
		}
	}
}
