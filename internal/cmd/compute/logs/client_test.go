// SPDX-License-Identifier: AGPL-3.0-only

package logs

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	logsapi "go.miloapis.com/telemetry/cli/logs"

	"go.datum.net/compute/internal/cmd/compute/util"
)

func TestLogsClientSendsUserAgent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake credentials helper is a shell script")
	}
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("User-Agent")
		_, _ = w.Write([]byte(`{"status":"success","data":[]}`))
	}))
	defer srv.Close()

	helper := filepath.Join(t.TempDir(), "datumctl")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\necho token\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DATUM_API_HOST", srv.URL)
	t.Setenv("DATUM_CREDENTIALS_HELPER", helper)
	t.Setenv("DATUM_SESSION", "")

	c, err := newLogsClient("p-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.LabelValues(context.Background(), "instance", time.Now().Add(-time.Hour), time.Now()); err != nil {
		t.Fatal(err)
	}
	if got != util.UserAgent() {
		t.Errorf("User-Agent = %q, want %q", got, util.UserAgent())
	}
}

func TestWithHint(t *testing.T) {
	apiErr := func(code int) error {
		return fmt.Errorf("finding instance generations: %w",
			&logsapi.APIError{StatusCode: code, Status: fmt.Sprintf("%d %s", code, http.StatusText(code)), Detail: "denied"})
	}
	tests := []struct {
		err  error
		want string
	}{
		{apiErr(http.StatusForbidden), "finding instance generations: logs query returned 403 Forbidden: denied — reading logs requires the o11y.miloapis.com logs.query permission on this project"},
		{apiErr(http.StatusUnauthorized), "finding instance generations: logs query returned 401 Unauthorized: denied — run 'datumctl login' to refresh your credentials"},
		{apiErr(http.StatusBadRequest), "finding instance generations: logs query returned 400 Bad Request: denied"},
		{apiErr(http.StatusBadGateway), "finding instance generations: logs query returned 502 Bad Gateway: denied"},
		{errors.New("other"), "other"},
	}
	for _, tt := range tests {
		got := withHint(tt.err)
		if got.Error() != tt.want {
			t.Errorf("withHint() = %q, want %q", got, tt.want)
		}
		if !errors.Is(got, tt.err) {
			t.Errorf("withHint(%v) doesn't wrap the original error", tt.err)
		}
	}
}
