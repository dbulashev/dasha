package logs

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/logs/background"
	"github.com/dbulashev/dasha/internal/logs/insights"
	"github.com/dbulashev/dasha/internal/logs/source"
)

const (
	settingLogCheckpoints           = "log_checkpoints"
	settingLogAutovacuumMinDuration = "log_autovacuum_min_duration"
	settingMaxWALSize               = "max_wal_size"
	settingCheckpointTimeout        = "checkpoint_timeout"
	settingLcMessages               = "lc_messages"
	settingInRecovery               = "in_recovery" // added by the query, not a GUC
)

type BackgroundQuery struct {
	Cluster  string
	From, To time.Time
	Host     string
}

type BackgroundResult struct {
	Scanned        int
	Partial        bool
	PartialReasons []string
	Covered        Span
	Report         background.Report
}

func (s *service) Background(ctx context.Context, q BackgroundQuery) (BackgroundResult, error) {
	if !s.insights.IsEnabled() {
		return BackgroundResult{}, ErrDisabled
	}

	const stream = source.StreamPostgreSQL

	b, err := s.resolve(ctx, q.Cluster, stream)
	if err != nil {
		return BackgroundResult{}, err
	}

	if err := validateWindow(b.cluster, q.From, q.To, q.Host); err != nil {
		return BackgroundResult{}, err
	}

	s.logRead(ctx, "log background", q.Cluster, b.sourceName, stream)

	hosts := scanHosts(b.cluster, q.Host)
	settings := s.backgroundSettingsAsync(ctx, b.cluster, hosts)

	params := source.StreamParams{ //nolint:exhaustruct
		Cluster: b.cluster,
		Stream:  stream,
		From:    q.From,
		To:      q.To,
		Filter:  backgroundFilter(q.Host, b.fields),
	}

	params.Filter = narrow(ctx, b.provider, params).Filter

	scanCtx, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.TimeoutSeconds)*time.Second)
	defer cancel()

	fm := b.fields

	// A source that does not narrow by words hands out plans as well.
	limits := s.scanBudget(func(rec source.Record) bool {
		_, ok := insights.Detect(rec.Fields[fm.Text], "")

		return ok
	})

	var covered Span

	collector := background.NewCollector()

	st, scanErr := s.scan(scanCtx, b, params, limits, func(rec source.Record) bool {
		covered.add(rec.Timestamp)
		collector.Add(background.Record{
			Timestamp: rec.Timestamp,
			Host:      recordHost(b.cluster, fm, rec.Fields[fm.Host]),
			Severity:  rec.Fields[fm.Severity],
			Text:      rec.Fields[fm.Text],
			Context:   rec.Fields[fm.Context],
		})

		return true
	})

	known := settings()

	reasons, err := partialReasons(st, scanErr, limits, false)
	if err != nil {
		return BackgroundResult{}, err
	}

	return BackgroundResult{
		Scanned:        st.Records,
		Partial:        len(reasons) > 0,
		PartialReasons: reasons,
		Covered:        covered,
		Report:         collector.Build(hosts, known),
	}, nil
}

func backgroundFilter(host string, fm source.FieldMap) source.Filter {
	return source.Filter{ //nolint:exhaustruct
		Host:       host,
		Severities: planSeverities([]string{"LOG", "ERROR"}, fm),
		Words:      [][]string{{"checkpoint", "automatic", "autovacuum", "max_wal_size"}},
	}
}

// Returns "" when the host is not identified. The longest name wins, so db.a.example
// goes to db.a rather than db; an exact match is always the longest.
func recordHost(cluster config.Cluster, fm source.FieldMap, logged string) string {
	if len(cluster.Hosts) == 1 {
		return cluster.Hosts[0].String()
	}

	best := ""

	for _, h := range cluster.Hosts {
		if name := h.String(); len(name) > len(best) && fm.MatchesHost(name, logged) {
			best = name
		}
	}

	return best
}

// Each host has its own time limit. A host that does not answer is left out.
func (s *service) backgroundSettingsAsync(
	ctx context.Context,
	cluster config.Cluster,
	hosts []string,
) func() map[string]background.Settings {
	out := make(map[string]background.Settings, len(hosts))

	if s.settings == nil {
		return func() map[string]background.Settings { return out }
	}

	var (
		wg sync.WaitGroup
		mu sync.Mutex
	)

	for _, host := range hosts {
		wg.Go(func() {
			v, err := s.backgroundSettings(ctx, cluster.Name.String(), host)
			if err != nil {
				s.logger.Warn("log background: settings unavailable",
					zap.String("cluster", cluster.Name.String()),
					zap.String("instance", host),
					zap.Error(err))

				return
			}

			mu.Lock()
			defer mu.Unlock()

			out[host] = v
		})
	}

	return func() map[string]background.Settings {
		wg.Wait()

		return out
	}
}

func (s *service) backgroundSettings(ctx context.Context, cluster, host string) (background.Settings, error) {
	ctx, cancel := context.WithTimeout(ctx, settingsTimeout)
	defer cancel()

	values, err := s.settings.GetBackgroundLogSettings(ctx, cluster, host)
	if err != nil {
		return background.Settings{}, fmt.Errorf("read settings: %w", err)
	}

	return newBackgroundSettings(values)
}

// A value that cannot be read is an error: a zero would pass for a setting that is off.
func newBackgroundSettings(values map[string]string) (background.Settings, error) {
	logCheckpoints, ok := parseBoolSetting(values[settingLogCheckpoints])
	if !ok {
		return background.Settings{}, fmt.Errorf("unexpected %s %q", settingLogCheckpoints, values[settingLogCheckpoints])
	}

	inRecovery, err := strconv.ParseBool(values[settingInRecovery])
	if err != nil {
		return background.Settings{}, fmt.Errorf("%s: %w", settingInRecovery, err)
	}

	minDuration, err := strconv.Atoi(values[settingLogAutovacuumMinDuration])
	if err != nil {
		return background.Settings{}, fmt.Errorf("%s: %w", settingLogAutovacuumMinDuration, err)
	}

	maxWALSize, err := strconv.ParseInt(values[settingMaxWALSize], 10, 64)
	if err != nil {
		return background.Settings{}, fmt.Errorf("%s: %w", settingMaxWALSize, err)
	}

	timeout, err := strconv.ParseInt(values[settingCheckpointTimeout], 10, 64)
	if err != nil {
		return background.Settings{}, fmt.Errorf("%s: %w", settingCheckpointTimeout, err)
	}

	return background.Settings{
		LogCheckpoints:             logCheckpoints,
		LogAutovacuumMinDurationMs: minDuration,
		MaxWALSizeMB:               maxWALSize,
		CheckpointTimeoutS:         timeout,
		LcMessages:                 values[settingLcMessages],
		InRecovery:                 inRecovery,
	}, nil
}
