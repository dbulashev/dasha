// Package explain parses EXPLAIN and auto_explain plans into one tree, hashes
// its shape and runs the rule catalog. No pgx, no log provider.
package explain

type Source string

const (
	SourceExplain Source = "explain"
	SourceLog     Source = "log"
)

type Format string

const (
	FormatText Format = "text"
	FormatJSON Format = "json"
)

// As PostgreSQL prints Parent Relationship.
const (
	RelOuter    = "Outer"
	RelInner    = "Inner"
	RelMember   = "Member"
	RelSubquery = "Subquery"
	RelInitPlan = "InitPlan"
	RelSubPlan  = "SubPlan"
)

// Decided while parsing, never from the source or server config: a log plan with
// log_analyze = off and a GENERIC_PLAN must get the same rules.
type Capabilities struct {
	Actual   bool
	Buffers  bool
	Timing   bool
	Settings bool
}

type Plan struct {
	Source        Source
	Format        Format
	Generic       bool // GENERIC_PLAN: parameters are not substituted
	QueryText     string
	QueryParams   string // absent before pg16
	QueryID       int64
	HasQueryID    bool
	Duration      *float64 // ms, known from a log record only
	PlanningTime  *float64
	ExecutionTime *float64
	Root          Node
	Triggers      []Trigger
	JIT           *JIT
	Settings      map[string]string
	Caps          Capabilities
}

// Type is the JSON name ("Aggregate"); modifiers the text format folds into it
// (Parallel, HashAggregate, Hash Left Join, Insert on) are kept apart so both
// formats yield the same tree.
type Node struct {
	Type          string
	Relation      string
	Schema        string
	Alias         string // empty when it repeats the relation name
	IndexName     string
	ParentRel     string
	SubplanName   string
	Parallel      bool
	PartialMode   string // Partial / Finalize
	Strategy      string // Aggregate: Plain / Sorted / Hashed / Mixed
	JoinType      string // Inner / Left / Right / Full / Semi / Anti
	ScanDirection string // Forward / Backward / NoMovement
	Operation     string // ModifyTable: Insert / Update / Delete / Merge

	StartupCost float64
	TotalCost   float64
	PlanRows    float64
	PlanWidth   int

	Actual *Actual // nil when the plan was built without ANALYZE

	Filter      string
	IndexCond   string
	RecheckCond string
	// A merge join prints both its condition and a join filter.
	HashCond   string
	MergeCond  string
	JoinFilter string
	SortKey    []string
	// A join counts join-condition and own-qual rejects apart.
	RowsRemovedByFilter     *float64
	RowsRemovedByJoinFilter *float64
	HeapFetches             *float64
	SortMethod              string
	SortSpaceKB             *float64
	SortSpaceType           string
	WorkersPlanned          *int
	WorkersLaunched         *int
	HeapBlocksExact         *float64
	HeapBlocksLossy         *float64
	Buffers                 *Buffers

	Children []Node
}

// Rows and times are per loop, as PostgreSQL prints them; the whole output is
// Rows × Loops.
type Actual struct {
	StartupTime float64
	TotalTime   float64
	Rows        float64
	Loops       float64
}

func (a *Actual) TotalRows() float64 {
	if a == nil {
		return 0
	}

	return a.Rows * a.Loops
}

type Buffers struct {
	SharedHit     float64
	SharedRead    float64
	SharedDirtied float64
	SharedWritten float64
	LocalHit      float64
	LocalRead     float64
	LocalDirtied  float64
	LocalWritten  float64
	TempRead      float64
	TempWritten   float64
}

type Trigger struct {
	Name     string
	Relation string
	Time     float64
	Calls    float64
}

type JIT struct {
	Functions    int
	Generation   *float64
	Inlining     *float64
	Optimization *float64
	Emission     *float64
	Total        *float64
}

// path is the child indexes from the root; returning false prunes the subtree.
func (p *Plan) Walk(fn func(path []int, n *Node) bool) {
	walk(&p.Root, nil, fn)
}

func walk(n *Node, path []int, fn func([]int, *Node) bool) {
	if !fn(path, n) {
		return
	}

	for i := range n.Children {
		walk(&n.Children[i], append(append([]int{}, path...), i), fn)
	}
}

func (p *Plan) NodeAt(path []int) *Node {
	n := &p.Root
	for _, i := range path {
		if i < 0 || i >= len(n.Children) {
			return nil
		}

		n = &n.Children[i]
	}

	return n
}

func (p *Plan) NodeCount() int {
	count := 0
	p.Walk(func(_ []int, _ *Node) bool {
		count++

		return true
	})

	return count
}

func (n *Node) SelfCost() float64 {
	self := n.TotalCost
	for i := range n.Children {
		self -= n.Children[i].TotalCost
	}

	if self < 0 {
		return 0
	}

	return self
}
