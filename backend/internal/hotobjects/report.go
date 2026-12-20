package hotobjects

import (
	"math"
	"slices"
	"sort"
	"time"
)

type ObjectKey struct {
	Kind Kind
	ObjectRef
}

func Key(kind Kind, schema, object string) ObjectKey {
	return ObjectKey{Kind: kind, Schema: schema, Object: object}
}

// Works for both cumulatives and deltas.
func RankKey(kind Kind, class Class, c Counters) int64 {
	switch kind {
	case KindTable:
		switch class {
		case ClassReads:
			return c["seq_tup_read"] + c["idx_tup_fetch"]
		case ClassWrites:
			return c["n_tup_ins"] + c["n_tup_upd"] + c["n_tup_del"]
		case ClassIO:
			return c["heap_blks_read"] + c["idx_blks_read"] + c["toast_blks_read"]
		}
	case KindIndex:
		switch class {
		case ClassReads:
			return c["idx_tup_read"]
		case ClassIO:
			return c["idx_blks_read"]
		}
	}

	return 0
}

func ClassesFor(kind Kind) []Class {
	if kind == KindIndex {
		return IndexClasses
	}

	return TableClasses
}

// Not ok when a counter went backwards: the object was recreated under the same
// name. A key missing from prev counts as zero (new counter after a PG upgrade).
func Delta(prev, cur Counters) (Counters, bool) {
	out := make(Counters, len(cur))

	for k, cv := range cur {
		pv := prev[k]
		if cv < pv {
			return nil, false
		}

		out[k] = cv - pv
	}

	return out, true
}

type HostSample struct {
	Instance   string
	CapturedAt time.Time
	StatsReset *time.Time
	InRecovery bool
	Rows       []AnchorRow
}

// Anchors are nil on the first run. PrevWindow comes from the latest snapshot
// that has a window for this host.
type BuildInput struct {
	Sample     HostSample
	Anchors    map[ObjectKey]AnchorRow
	PrevWindow *HostWindow
}

// The sample query already sums hash-partition leaves into the parent, so one
// row per host maps to one aggObject.
type aggObject struct {
	kind      Kind
	schema    string
	object    string
	tableName string
	sizeBytes int64
	delta     Counters
	perHost   map[string]HostDelta
}

// hostsMissing are hosts that could not be sampled; they only mark the snapshot partial.
func BuildSnapshot(
	clusterName, database string,
	capturedAt time.Time,
	inputs []BuildInput,
	hostsMissing []string,
	topN int,
) Snapshot {
	snap := Snapshot{ //nolint:exhaustruct
		ClusterName:  clusterName,
		Database:     database,
		CapturedAt:   capturedAt,
		Windows:      make(map[string]HostWindow, len(inputs)),
		HostsMissing: hostsMissing,
		Coverage:     map[Class]KindRatio{},
		Histograms:   map[Class]KindHistogram{},
	}

	agg := map[ObjectKey]*aggObject{}

	for _, in := range inputs {
		complete := epochIntact(in)

		from := capturedAt

		if len(in.Anchors) > 0 {
			for _, a := range in.Anchors {
				from = a.CapturedAt

				break
			}
		} else {
			complete = false // first run: nothing to delta against
		}

		snap.Windows[in.Sample.Instance] = HostWindow{
			From:          from,
			To:            in.Sample.CapturedAt,
			Complete:      complete,
			StatsReset:    in.Sample.StatsReset,
			ObservedSince: observedSince(in, complete, capturedAt),
		}

		for _, row := range in.Sample.Rows {
			k := Key(row.Kind, row.Schema, row.Object)

			o, ok := agg[k]
			if !ok {
				o = &aggObject{ //nolint:exhaustruct
					kind:      row.Kind,
					schema:    row.Schema,
					object:    row.Object,
					tableName: row.TableName,
					delta:     Counters{},
					perHost:   map[string]HostDelta{},
				}
				agg[k] = o
			}

			// What a DROP would reclaim is the largest copy across hosts.
			o.sizeBytes = max(o.sizeBytes, row.SizeBytes)

			if !complete {
				continue
			}

			anchor, ok := in.Anchors[k]
			if !ok {
				continue // new object on this host: no baseline yet
			}

			if anchor.PartSig != row.PartSig {
				continue // partition set changed since the anchor: summed counters not comparable
			}

			d, ok := Delta(anchor.Counters, row.Counters)
			if !ok {
				continue // recreated under the same name
			}

			for ck, cv := range d {
				o.delta[ck] += cv
			}

			o.perHost[in.Sample.Instance] = HostDelta{Complete: true, InRecovery: in.Sample.InRecovery, Delta: d}
		}
	}

	for _, kind := range []Kind{KindTable, KindIndex} {
		for _, class := range ClassesFor(kind) {
			snap.rankClass(kind, class, agg, topN)
		}
	}

	sortTop(snap.Top)

	return snap
}

func observedSince(in BuildInput, complete bool, capturedAt time.Time) *time.Time {
	switch {
	case in.Sample.InRecovery:
		return nil
	case complete && in.PrevWindow != nil && in.PrevWindow.ObservedSince != nil:
		return in.PrevWindow.ObservedSince
	default:
		return &capturedAt
	}
}

func AdvanceQuiet(in BuildInput, capturedAt time.Time) []AnchorRow {
	out := make([]AnchorRow, len(in.Sample.Rows))
	intact := epochIntact(in)

	for i, row := range in.Sample.Rows {
		row.QuietSince = nil

		if row.Kind == KindTable && !in.Sample.InRecovery {
			row.QuietSince = quietSince(in, intact, row, capturedAt)
		}

		out[i] = row
	}

	return out
}

func quietSince(in BuildInput, intact bool, row AnchorRow, capturedAt time.Time) *time.Time {
	anchor, ok := in.Anchors[Key(row.Kind, row.Schema, row.Object)]
	if !ok || anchor.QuietSince == nil || !intact || anchor.PartSig != row.PartSig {
		return &capturedAt
	}

	d, ok := Delta(anchor.Counters, row.Counters)
	if !ok || RankKey(KindTable, ClassWrites, d) != 0 {
		return &capturedAt
	}

	return anchor.QuietSince
}

// Any stats_reset mismatch with the anchors, including NULL vs not NULL, breaks
// every delta of the host.
func epochIntact(in BuildInput) bool {
	if len(in.Anchors) == 0 {
		return false
	}

	var anchorReset *time.Time

	for _, a := range in.Anchors {
		anchorReset = a.StatsReset

		break
	}

	cur := in.Sample.StatsReset

	switch {
	case anchorReset == nil && cur == nil:
		return true
	case anchorReset == nil || cur == nil:
		return false
	default:
		return anchorReset.Equal(*cur)
	}
}

func (s *Snapshot) rankClass(kind Kind, class Class, agg map[ObjectKey]*aggObject, topN int) {
	type ranked struct {
		obj *aggObject
		key int64
	}

	var all []ranked

	for _, o := range agg {
		if o.kind != kind || len(o.perHost) == 0 {
			continue
		}

		all = append(all, ranked{obj: o, key: RankKey(kind, class, o.delta)})
	}

	sort.Slice(all, func(i, j int) bool {
		if all[i].key != all[j].key {
			return all[i].key > all[j].key
		}
		// Deterministic order among equals.
		if all[i].obj.schema != all[j].obj.schema {
			return all[i].obj.schema < all[j].obj.schema
		}

		return all[i].obj.object < all[j].obj.object
	})

	n := min(topN, len(all))

	// Idle objects stay out of the top, otherwise small schemas pad it with them;
	// they go to the tail histogram.
	for n > 0 && all[n-1].key <= 0 {
		n--
	}

	var sumTop, sumTail, maxTail int64

	tailKeys := make([]float64, 0, len(all)-n)

	for i, r := range all {
		if i < n {
			sumTop += r.key

			s.Top = append(s.Top, TopEntry{
				Rank:      i + 1,
				Kind:      kind,
				Class:     class,
				Schema:    r.obj.schema,
				Object:    r.obj.object,
				TableName: r.obj.tableName,
				SizeBytes: r.obj.sizeBytes,
				Delta:     r.obj.delta,
				PerHost:   r.obj.perHost,
			})

			continue
		}

		sumTail += r.key
		maxTail = max(maxTail, r.key)
		tailKeys = append(tailKeys, float64(r.key))
	}

	hist := &Histogram{ //nolint:exhaustruct
		Deciles: deciles(tailKeys),
		Upper:   quantiles(tailKeys, hotUpperProbs),
		Count:   len(tailKeys),
		Sum:     sumTail,
		Max:     maxTail,
	}

	cov := 1.0
	if sumTop+sumTail > 0 {
		cov = float64(sumTop) / float64(sumTop+sumTail)
	}

	kh := s.Histograms[class]
	kr := s.Coverage[class]

	if kind == KindTable {
		kh.Tables = hist
		kr.Tables = cov
	} else {
		kh.Indexes = hist
		kr.Indexes = cov
	}

	s.Histograms[class] = kh
	s.Coverage[class] = kr
}

var (
	hotDecileProbs = []float64{0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7, 0.8, 0.9}
	hotUpperProbs  = []float64{0.95, 0.99}
)

// Nearest-rank. The -1e-9 keeps an exact rank (0.3*10) from rounding up to the
// next object.
func quantiles(vals, probs []float64) []float64 {
	if len(vals) == 0 {
		return []float64{}
	}

	sorted := slices.Clone(vals)
	sort.Float64s(sorted)

	n := len(sorted)
	out := make([]float64, 0, len(probs))

	for _, p := range probs {
		idx := min(max(int(math.Ceil(p*float64(n)-1e-9)), 1), n)

		out = append(out, sorted[idx-1])
	}

	return out
}

func deciles(vals []float64) []float64 {
	return quantiles(vals, hotDecileProbs)
}

// Fraction of tail objects v exceeds, interpolated over 0 → deciles → P95/P99 → Max.
// v <= 0 gives 0 so an all-zero tail does not read as hot.
func (h *Histogram) Percentile(v float64) float64 {
	if h == nil || len(h.Deciles) != len(hotDecileProbs) || v <= 0 {
		return 0
	}

	probs := make([]float64, 1, 1+len(hotDecileProbs)+len(hotUpperProbs)+1)
	vals := make([]float64, 1, cap(probs)) // probs[0]=vals[0]=0: the origin

	probs = append(probs, hotDecileProbs...)
	vals = append(vals, h.Deciles...)

	if len(h.Upper) == len(hotUpperProbs) {
		probs = append(probs, hotUpperProbs...)
		vals = append(vals, h.Upper...)
	}

	if m := float64(h.Max); m > vals[len(vals)-1] {
		probs = append(probs, 1.0)
		vals = append(vals, m)
	}

	// Strictly above: on a flat segment (an idle tail's zero deciles) v is not
	// credited above the flat value.
	for i := 1; i < len(vals); i++ {
		if v >= vals[i] {
			continue
		}

		lo, hi := vals[i-1], vals[i]

		return probs[i-1] + (probs[i]-probs[i-1])*(v-lo)/(hi-lo)
	}

	return probs[len(probs)-1]
}

func sortTop(top []TopEntry) {
	sort.Slice(top, func(i, j int) bool {
		if top[i].Kind != top[j].Kind {
			return top[i].Kind < top[j].Kind
		}

		if top[i].Class != top[j].Class {
			return top[i].Class < top[j].Class
		}

		return top[i].Rank < top[j].Rank
	})
}
