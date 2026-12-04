// SPDX-License-Identifier: AGPL-3.0-only

package logs

import (
	"context"
	"io"
	"time"

	"go.miloapis.com/telemetry/cli/logql"
	logsapi "go.miloapis.com/telemetry/cli/logs"
)

// FollowLines streams the lines every instance of workload logs from since
// on, oldest first, passing each line's text to emit until ctx is done. It is
// the building block for commands that run a workload and wait on what it
// prints, such as "build --remote". Like "logs --follow", it polls, so lines
// arrive up to a couple of seconds late. Outages are reported to status.
func FollowLines(ctx context.Context, project, workload string, since time.Time, status io.Writer, emit func(string)) error {
	lc, err := newLogsClient(project)
	if err != nil {
		return err
	}
	return followLines(ctx, lc, workload, since, status, emit)
}

func followLines(ctx context.Context, q logsapi.Querier, workload string, since time.Time, status io.Writer, emit func(string)) error {
	var sel logql.Selector
	sel.Eq(labelWorkload, workload)
	query := sel.String()

	f := &logsapi.Follower{Querier: q, Query: query, Status: status}
	// The backlog is what the workload logged before following began; the
	// follower then neither repeats it nor goes back past it.
	var backlog []logsapi.Entry
	err := logsapi.All(ctx, q, query, since, time.Now().Add(time.Minute), func(e logsapi.Entry) {
		backlog = append(backlog, e)
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return withHint(err)
	}
	f.Backlog(backlog...)
	for _, e := range backlog {
		emit(e.Line)
	}
	err = f.Run(ctx, func(e logsapi.Entry) { emit(e.Line) })
	if ctx.Err() != nil {
		return nil
	}
	return withHint(err)
}
