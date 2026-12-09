package derivedmaintenance

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/processlock"
	"github.com/seakee/cpa-manager-plus/apps/manager-server/internal/repository/usageaggregate"
	_ "modernc.org/sqlite"
)

type repairHourlyIdentityOptions struct {
	DBPath     string
	Apply      bool
	FromMS     int64
	ToMS       int64
	MaxBuckets int
}

func RunRepairHourlyIdentity(ctx context.Context, args []string, stdout io.Writer, stderr io.Writer) error {
	opts, err := parseRepairHourlyIdentityArgs(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	dbPath, err := resolveDBPath(opts.DBPath)
	if err != nil {
		return err
	}
	if err := validateDatabaseFile(dbPath); err != nil {
		return err
	}
	databaseLock, err := processlock.Acquire(dbPath)
	if err != nil {
		return fmt.Errorf("acquire offline hourly identity repair lock; stop Manager Server and retry: %w", err)
	}
	defer func() { _ = databaseLock.Close() }()
	dbPath = databaseLock.DatabasePath()
	if err := validateManagerDB(ctx, dbPath); err != nil {
		return err
	}

	db, err := sql.Open("sqlite", repairSQLiteDSN(dbPath))
	if err != nil {
		return fmt.Errorf("open sqlite %s: %w", dbPath, err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	repo := usageaggregate.New(db)
	result, err := repo.RepairHourlyIdentity(ctx, usageaggregate.HourlyIdentityRepairOptions{
		DryRun:     !opts.Apply,
		FromMS:     opts.FromMS,
		ToMS:       opts.ToMS,
		MaxBuckets: opts.MaxBuckets,
		NowMS:      time.Now().UnixMilli(),
	})
	if err != nil {
		return fmt.Errorf("repair usage hourly identity: %w", err)
	}

	encoder := json.NewEncoder(stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(result); err != nil {
		return fmt.Errorf("write repair usage hourly identity result: %w", err)
	}
	return nil
}

func parseRepairHourlyIdentityArgs(args []string, stderr io.Writer) (repairHourlyIdentityOptions, error) {
	opts := repairHourlyIdentityOptions{
		MaxBuckets: usageaggregate.DefaultRepairMaxBuckets,
	}
	fs := flag.NewFlagSet("repair-usage-hourly-identity", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.DBPath, "db-path", "", "SQLite database path; defaults to Manager Server config")
	fs.BoolVar(&opts.Apply, "apply", false, "Apply verified repairs to usage_hourly_aggregate_v1 (default is dry-run)")
	fs.Int64Var(&opts.FromMS, "from-ms", 0, "Optional inclusive lower bound on bucket_ms (Unix ms)")
	fs.Int64Var(&opts.ToMS, "to-ms", 0, "Optional exclusive upper bound on bucket_ms (Unix ms)")
	fs.IntVar(&opts.MaxBuckets, "max-buckets", usageaggregate.DefaultRepairMaxBuckets, "Maximum number of drifted hourly buckets to process per run (max 5000)")
	fs.Usage = func() {
		_, _ = fmt.Fprintln(stderr, "Usage: cpa-manager-plus repair-usage-hourly-identity [--db-path PATH] [--apply] [--from-ms N] [--to-ms N] [--max-buckets N]")
		_, _ = fmt.Fprintln(stderr, "Stop Manager Server before running this offline command.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return repairHourlyIdentityOptions{}, err
	}
	if fs.NArg() > 0 {
		return repairHourlyIdentityOptions{}, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	seen := map[string]bool{}
	fs.Visit(func(f *flag.Flag) {
		seen[f.Name] = true
	})
	if opts.FromMS < 0 {
		return repairHourlyIdentityOptions{}, fmt.Errorf("%w: --from-ms must be non-negative", usageaggregate.ErrHourlyIdentityRepairInvalidRequest)
	}
	if seen["to-ms"] && opts.ToMS <= 0 {
		return repairHourlyIdentityOptions{}, fmt.Errorf("%w: --to-ms must be positive", usageaggregate.ErrHourlyIdentityRepairInvalidRequest)
	}
	if opts.ToMS < 0 {
		return repairHourlyIdentityOptions{}, fmt.Errorf("%w: --to-ms must be non-negative", usageaggregate.ErrHourlyIdentityRepairInvalidRequest)
	}
	if seen["from-ms"] && seen["to-ms"] && opts.FromMS >= opts.ToMS {
		return repairHourlyIdentityOptions{}, fmt.Errorf("%w: --from-ms must be less than --to-ms", usageaggregate.ErrHourlyIdentityRepairInvalidRequest)
	}
	if opts.FromMS > 0 && opts.ToMS > 0 && opts.FromMS >= opts.ToMS {
		return repairHourlyIdentityOptions{}, fmt.Errorf("%w: --from-ms must be less than --to-ms", usageaggregate.ErrHourlyIdentityRepairInvalidRequest)
	}
	if opts.MaxBuckets <= 0 {
		return repairHourlyIdentityOptions{}, fmt.Errorf("%w: --max-buckets must be positive", usageaggregate.ErrHourlyIdentityRepairInvalidRequest)
	}
	if opts.MaxBuckets > usageaggregate.MaxRepairMaxBuckets {
		opts.MaxBuckets = usageaggregate.MaxRepairMaxBuckets
	}
	return opts, nil
}

func repairSQLiteDSN(path string) string {
	uriPath := filepath.ToSlash(path)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	dsn := &url.URL{
		Scheme: "file",
		Path:   uriPath,
	}
	query := dsn.Query()
	query.Add("_txlock", "immediate")
	query.Add("_pragma", "busy_timeout(5000)")
	query.Add("_pragma", "foreign_keys(1)")
	query.Add("_pragma", "synchronous(FULL)")
	dsn.RawQuery = query.Encode()
	return dsn.String()
}
