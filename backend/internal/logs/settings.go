package logs

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/explain"
	"github.com/dbulashev/dasha/internal/logs/source"
)

// The auto_explain settings exist only while the library is loaded, so their presence tells whether it is.
const (
	settingPrefix         = "auto_explain."
	settingLogMinDuration = "auto_explain.log_min_duration"
	settingLogAnalyze     = "auto_explain.log_analyze"
	settingLogFormat      = "auto_explain.log_format"
	settingLogLevel       = "auto_explain.log_level"
	settingComputeQueryID = "compute_query_id"
	settingWorkMem        = "work_mem"
)

// A cluster that does not answer must not spend the budget of the log read.
const settingsTimeout = 5 * time.Second

// Defined here so a cluster Dasha cannot reach leaves the diagnosis out instead of failing the scan.
type ClusterSettings interface {
	GetPlanLogSettings(ctx context.Context, clusterName, instanceName string) (map[string]string, error)
	GetBackgroundLogSettings(ctx context.Context, clusterName, instanceName string) (map[string]string, error)
}

// AutoExplain false means the library is not loaded and the rest is unset.
type Configuration struct {
	Instance         string
	AutoExplain      bool
	LogMinDurationMs *int
	LogAnalyze       *bool
	LogFormat        string
	LogLevel         string
	ComputeQueryID   string
	// Instance default, not the value a statement ran with: auto_explain.log_settings
	// prints work_mem only where it differs from the built-in default.
	WorkMemKB *int64
}

// A plan that printed work_mem itself keeps its own value.
func planContext(l planLogging) explain.Context {
	return explain.Context{WorkMemKB: l.WorkMemKB} //nolint:exhaustruct
}

// Levels is empty unless every host the scan covers answered.
type planLogging struct {
	Config *Configuration
	Levels []string
	// A plan carries no host, so this is set only where every host reported the same value.
	WorkMemKB *int64
}

// A host that does not answer is left out; the second value says whether all did.
func (s *service) readSettings(ctx context.Context, cluster config.Cluster, hosts []string) ([]*Configuration, bool) {
	if s.settings == nil || len(hosts) == 0 {
		return nil, false
	}

	ctx, cancel := context.WithTimeout(ctx, settingsTimeout)
	defer cancel()

	out := make([]*Configuration, 0, len(hosts))

	for _, host := range hosts {
		values, err := s.settings.GetPlanLogSettings(ctx, cluster.Name.String(), host)
		if err != nil {
			s.logger.Warn("log insights: plan logging settings unavailable",
				zap.String("cluster", cluster.Name.String()),
				zap.String("instance", host),
				zap.Error(err))

			continue
		}

		cfg := newConfiguration(values)
		cfg.Instance = host

		out = append(out, cfg)
	}

	return out, len(out) == len(hosts)
}

// Reads while the caller scans: a scan that does not narrow by the settings must not wait for them.
func (s *service) planLoggingAsync(
	ctx context.Context,
	cluster config.Cluster,
	host string,
) func() planLogging {
	done := make(chan planLogging, 1)

	go func() { done <- s.planLogging(ctx, cluster, host) }()

	return func() planLogging { return <-done }
}

func (s *service) planLogging(ctx context.Context, cluster config.Cluster, host string) planLogging {
	cfgs, complete := s.readSettings(ctx, cluster, scanHosts(cluster, host))

	out := planLogging{} //nolint:exhaustruct
	if len(cfgs) == 0 {
		return out
	}

	out.Config = cfgs[0]

	if !complete {
		return out
	}

	out.WorkMemKB = sharedWorkMemKB(cfgs)

	for _, cfg := range cfgs {
		if cfg.LogLevel != "" && !slices.Contains(out.Levels, cfg.LogLevel) {
			out.Levels = append(out.Levels, cfg.LogLevel)
		}
	}

	return out
}

func sharedWorkMemKB(cfgs []*Configuration) *int64 {
	kb := cfgs[0].WorkMemKB
	if kb == nil {
		return nil
	}

	for _, cfg := range cfgs[1:] {
		if cfg.WorkMemKB == nil || *cfg.WorkMemKB != *kb {
			return nil
		}
	}

	return kb
}

func scanHosts(cluster config.Cluster, host string) []string {
	if host != "" {
		return []string{host}
	}

	out := make([]string, 0, len(cluster.Hosts))
	for _, h := range cluster.Hosts {
		out = append(out, h.String())
	}

	return out
}

func newConfiguration(values map[string]string) *Configuration {
	cfg := &Configuration{ //nolint:exhaustruct
		ComputeQueryID: values[settingComputeQueryID],
	}

	if kb, ok := explain.ParseMemKB(values[settingWorkMem]); ok {
		cfg.WorkMemKB = &kb
	}

	for name := range values {
		if strings.HasPrefix(name, settingPrefix) {
			cfg.AutoExplain = true

			break
		}
	}

	if !cfg.AutoExplain {
		return cfg
	}

	if ms, err := strconv.Atoi(values[settingLogMinDuration]); err == nil {
		cfg.LogMinDurationMs = &ms
	}

	if on, ok := parseBoolSetting(values[settingLogAnalyze]); ok {
		cfg.LogAnalyze = &on
	}

	cfg.LogFormat = values[settingLogFormat]
	cfg.LogLevel = values[settingLogLevel]

	return cfg
}

func parseBoolSetting(v string) (bool, bool) {
	switch v {
	case "on":
		return true, true
	case "off":
		return false, true
	default:
		return false, false
	}
}

// A level the source does not accept narrows nothing: dropping it would hide
// the records of the host that logs at it.
func planSeverities(levels []string, fm source.FieldMap) []string {
	if len(levels) == 0 {
		return nil
	}

	out := make([]string, 0, len(levels))

	for _, level := range levels {
		v, ok := fm.CanonicalSeverity(level)
		if !ok {
			return nil
		}

		out = append(out, v)
	}

	return out
}
