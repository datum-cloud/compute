// SPDX-License-Identifier: AGPL-3.0-only

package logs

import (
	"context"
	"io"
	"testing"
	"time"

	logsapi "go.miloapis.com/telemetry/cli/logs"
)

func TestFollowLinesEmitsBacklogThenStopsOnCancel(t *testing.T) {
	now := time.Now()
	fake := &fakeQuerier{entries: []logsapi.Entry{
		{Time: now.Add(-3 * time.Second), Line: "first", Labels: map[string]string{}},
		{Time: now.Add(-2 * time.Second), Line: "second", Labels: map[string]string{}},
	}}

	ctx, cancel := context.WithCancel(context.Background())
	var got []string
	err := followLines(ctx, fake, "build-abc", now.Add(-time.Minute), io.Discard, func(s string) {
		got = append(got, s)
		if len(got) == 2 {
			cancel()
		}
	})
	if err != nil {
		t.Fatalf("followLines: %v", err)
	}
	if len(got) != 2 || got[0] != "first" || got[1] != "second" {
		t.Fatalf("lines = %v, want [first second]", got)
	}
	if len(fake.queries) == 0 || fake.queries[0].Query != `{datum_workload_name="build-abc"}` {
		t.Fatalf("queries = %+v, want a selector on the workload name", fake.queries)
	}
}
