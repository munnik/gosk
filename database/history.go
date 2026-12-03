package database

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// The Signal K History API (writer/signalk_history.go) reads its data here.
// The rows are read raw, through time_bucket, never through the 5min/1hour
// continuous aggregates that exist beside gosk's schema on the servers:
// those cast through a function that silently drops every negative sample
// (astern revolutions, a negative net fuel rate), and a chart must not.
//
// mapped_data is a view over two hypertables (see migration
// 20231024113638_split_mapped_data): mapped_data_matching_context holds the
// rows a vessel produced about itself (context = origin), and
// mapped_data_other_context everything it heard about others, which is the
// AIS traffic around it - thousands of contexts on a busy river. The
// vessel's own context never has rows in the other table, by construction,
// so a request for it only touches the first; any other context is read
// from both, since on a central server another vessel's own readings sit
// in the first table and what the fleet heard about her over AIS in the
// second.
//
// Measured on a vessel node (2026-12-02, TimescaleDB 2.27, 7-day chunks,
// 2.2M own rows a week): 1 hour at 10 s takes 50 ms, 24 hours at 5 min
// 350 ms and 7 days at 1 hour 2.5 s, the last one a sequential scan of the
// current chunk since fifteen paths are a good part of its rows. An
// expression index on hashtext(origin) that the central databases carry
// was tried as a predicate and only ruined the row estimates.
const (
	historyBucketSelect = `
SELECT
	public.time_bucket($1::interval, "time") AS "bucket",
	"path",
	avg("number"),
	min("number"),
	max("number"),
	avg(sin("number")),
	avg(cos("number")),
	public.first("value", "time"),
	public.last("value", "time")
FROM (%s) AS "samples"
GROUP BY 1, 2
ORDER BY 1, 2`
	historyMatchingContextSamples = `
SELECT "time", "path", "value",
	CASE WHEN jsonb_typeof("value") = 'number' THEN ("value" #>> '{}')::double precision END AS "number"
FROM "mapped_data_matching_context"
WHERE "origin" = $2 AND "context" = $2 AND "path" = ANY($3::text[])
	AND "time" >= $4 AND "time" <= $5`
	historyOtherContextSamples = `
SELECT "time", "path", "value",
	CASE WHEN jsonb_typeof("value") = 'number' THEN ("value" #>> '{}')::double precision END AS "number"
FROM "mapped_data_other_context"
WHERE "context" = $2 AND "path" = ANY($3::text[])
	AND "time" >= $4 AND "time" <= $5`

	historyPathsMatchingContext = `SELECT DISTINCT "path" FROM "mapped_data_matching_context" WHERE "time" >= $1 AND "time" <= $2`
	historyPathsOtherContext    = `SELECT DISTINCT "path" FROM "mapped_data_other_context" WHERE "time" >= $1 AND "time" <= $2`
	historyPathsContextFilter   = ` AND "context" = $3`

	historyContextsQuery = `
SELECT DISTINCT "context" FROM "mapped_data_matching_context" WHERE "time" >= $1 AND "time" <= $2
UNION
SELECT DISTINCT "context" FROM "mapped_data_other_context" WHERE "time" >= $1 AND "time" <= $2
ORDER BY 1`
)

// HistoryBucket is what one path produced in one time_bucket: the plain
// statistics over its numeric samples (nil when the bucket had none, e.g. a
// bucket of positions), the sin/cos averages the circular mean of an angle
// is taken from, and the first and last sample as stored, whatever their
// JSON type, so a position or a navigation.state string can be read back
// too.
type HistoryBucket struct {
	Bucket     time.Time
	Path       string
	Average    *float64
	Min        *float64
	Max        *float64
	AverageSin *float64
	AverageCos *float64
	First      interface{}
	Last       interface{}
}

// ErrHistoryTimeout says the database did not answer within the timeout
// the caller gave ReadHistoryBuckets, or the caller's context ended first.
var ErrHistoryTimeout = errors.New("the history query was cancelled or timed out")

// ReadHistoryBuckets aggregates the samples of paths in vesselContext
// between from and to (both inclusive, as the History API has them) into
// buckets of resolution. selfContext is the vessel this process serves;
// it decides which hypertables are read, see the package comment above.
// Buckets come back ordered by time, then path; a bucket a path has no
// sample in is simply absent. The bucket timestamps are time_bucket's,
// aligned to multiples of resolution since the TimescaleDB epoch, so the
// first one can start before from.
//
// ctx should descend from the HTTP request's context so a client that
// gives up cancels the query; the statement also gets a server-side
// timeout of the context's remaining time so it cannot outlive a lost
// connection either.
func (db *PostgresqlDatabase) ReadHistoryBuckets(ctx context.Context, selfContext, vesselContext string, paths []string, from, to time.Time, resolution time.Duration) ([]HistoryBucket, error) {
	samples := historyMatchingContextSamples
	if vesselContext != selfContext {
		samples = historyMatchingContextSamples + "\nUNION ALL\n" + historyOtherContextSamples
	}
	query := fmt.Sprintf(historyBucketSelect, samples)

	result := make([]HistoryBucket, 0)
	err := db.historyQuery(ctx, query, []any{resolution, vesselContext, paths, from, to}, func(rows pgx.Rows) error {
		var b HistoryBucket
		if err := rows.Scan(&b.Bucket, &b.Path, &b.Average, &b.Min, &b.Max, &b.AverageSin, &b.AverageCos, &b.First, &b.Last); err != nil {
			return err
		}
		result = append(result, b)
		return nil
	})
	return result, err
}

// ReadHistoryPaths lists the paths that have at least one sample between
// from and to, for one context or, with vesselContext empty, for all of
// them.
func (db *PostgresqlDatabase) ReadHistoryPaths(ctx context.Context, vesselContext string, from, to time.Time) ([]string, error) {
	arguments := []any{from, to}
	matching, other := historyPathsMatchingContext, historyPathsOtherContext
	if vesselContext != "" {
		matching += historyPathsContextFilter
		other += historyPathsContextFilter
		arguments = append(arguments, vesselContext)
	}
	query := matching + "\nUNION\n" + other + "\nORDER BY 1"
	return db.historyStrings(ctx, query, arguments)
}

// ReadHistoryContexts lists the contexts that have at least one sample
// between from and to.
func (db *PostgresqlDatabase) ReadHistoryContexts(ctx context.Context, from, to time.Time) ([]string, error) {
	return db.historyStrings(ctx, historyContextsQuery, []any{from, to})
}

func (db *PostgresqlDatabase) historyStrings(ctx context.Context, query string, arguments []any) ([]string, error) {
	result := make([]string, 0)
	err := db.historyQuery(ctx, query, arguments, func(rows pgx.Rows) error {
		var s string
		if err := rows.Scan(&s); err != nil {
			return err
		}
		result = append(result, s)
		return nil
	})
	return result, err
}

// historyQuery runs query inside a read-only transaction whose
// statement_timeout is the context's remaining time, and hands every row
// to scan. SET LOCAL keeps the timeout to this transaction, so the pooled
// connection goes back unchanged.
func (db *PostgresqlDatabase) historyQuery(ctx context.Context, query string, arguments []any, scan func(rows pgx.Rows) error) error {
	pool := db.connection(ctx)
	if pool == nil || ctx.Err() != nil {
		return historyError(ctx, errors.New("no database connection"))
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return historyError(ctx, err)
	}
	defer func() {
		// the request's context may be gone by now; the rollback gets a
		// little time of its own rather than none or forever
		rollback, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(rollback)
	}()

	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return ErrHistoryTimeout
		}
		// statement_timeout takes an integer number of milliseconds; it is
		// a setting, so it cannot be a bind parameter.
		if _, err := tx.Exec(ctx, fmt.Sprintf("SET LOCAL statement_timeout = %d", remaining.Milliseconds()+1)); err != nil {
			return historyError(ctx, err)
		}
	}

	rows, err := tx.Query(ctx, query, arguments...)
	if err != nil {
		return historyError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		if err := scan(rows); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return historyError(ctx, err)
	}
	return nil
}

// historyError turns a cancelled context, or postgres's own
// statement_timeout (SQLSTATE 57014, query_canceled), into
// ErrHistoryTimeout so the HTTP layer can answer 504 rather than 500.
func historyError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ErrHistoryTimeout
	}
	if strings.Contains(err.Error(), "SQLSTATE 57014") {
		return ErrHistoryTimeout
	}
	return err
}
