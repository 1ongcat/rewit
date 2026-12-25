package telemetry

import (
	"time"

	"rewit/internal/xnu"
)

// OTel GenAI semantic convention attribute keys (Trace-to-Eval contract).
const (
	AttrGenAIAgentName           = "gen_ai.agent.name"
	AttrGenAIAgentDescription    = "gen_ai.agent.description"
	AttrGenAIConversationID      = "gen_ai.conversation.id"
	AttrGenAIInputMessages       = "gen_ai.input.messages"
	AttrGenAIOutputMessages      = "gen_ai.output.messages"
	AttrGenAISystemInstructions  = "gen_ai.system_instructions"
	AttrGenAIToolDefinitions     = "gen_ai.tool.definitions"
	EnvOTelSemconvStabilityOptIn = "OTEL_SEMCONV_STABILITY_OPT_IN"
	EnvOTelCaptureMessageContent = "OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT"
)

// AgentSpec describes an agent entry in the standard AgentData Trace-to-Eval contract.
type AgentSpec struct {
	AgentType   string   `json:"agent_type"`
	Instruction string   `json:"instruction,omitempty"`
	Tools       []string `json:"tools,omitempty"`
	SubAgents   []string `json:"sub_agents,omitempty"`
}

// TurnEvent captures a single OTel-aligned event inside an AgentTurn.
type TurnEvent struct {
	Name        string         `json:"name"`
	Timestamp   time.Time      `json:"timestamp"`
	MonotonicNs int64          `json:"monotonic_ns,omitempty"` // CLOCK_UPTIME_RAW
	Attributes  map[string]any `json:"attributes,omitempty"`
}

// AgentTurn represents one conversational/execution turn.
type AgentTurn struct {
	TurnID    string      `json:"turn_id"`
	TurnIndex int         `json:"turn_index"`
	Events    []TurnEvent `json:"events,omitempty"`
}

// AgentData mirrors the Vertex AI Gen AI Evaluation AgentData contract.
type AgentData struct {
	ConversationID string               `json:"conversation_id,omitempty"`
	Agents         map[string]AgentSpec `json:"agents"`
	Turns          []AgentTurn          `json:"turns"`
}

// TimeSeriesPoint records one (step, wall_time, monotonic_ns, value) measurement.
type TimeSeriesPoint struct {
	Step        int       `json:"step"`
	WallTime    time.Time `json:"wall_time"`
	MonotonicNs int64     `json:"monotonic_ns"`
	Value       float64   `json:"value"`
}

// ExperimentRun implements Vertex AI Experiments' 3-part metrics model:
// Params (config inputs), SummaryMetrics (final converged values), and
// TimeSeriesMetrics (step-indexed series with overwrite-on-same-step semantics).
type ExperimentRun struct {
	RunID             string                       `json:"run_id"`
	Branch            string                       `json:"branch,omitempty"`
	Params            map[string]any               `json:"params,omitempty"`
	SummaryMetrics    map[string]float64           `json:"summary_metrics,omitempty"`
	TimeSeriesMetrics map[string][]TimeSeriesPoint `json:"time_series_metrics,omitempty"`
}

// NewExperimentRun initializes an ExperimentRun.
func NewExperimentRun(runID, branch string) *ExperimentRun {
	return &ExperimentRun{
		RunID:             runID,
		Branch:            branch,
		Params:            make(map[string]any),
		SummaryMetrics:    make(map[string]float64),
		TimeSeriesMetrics: make(map[string][]TimeSeriesPoint),
	}
}

// LogTimeSeriesMetric logs a value at step using CLOCK_UPTIME_RAW monotonic timestamps.
// Writing to an existing step overwrites that step's point (Vertex AI Experiments semantics).
func (r *ExperimentRun) LogTimeSeriesMetric(key string, step int, value float64) {
	mono, _ := xnu.MonotonicUptime()
	pt := TimeSeriesPoint{
		Step:        step,
		WallTime:    time.Now().UTC(),
		MonotonicNs: mono.Nanoseconds(),
		Value:       value,
	}
	series := r.TimeSeriesMetrics[key]
	for i := range series {
		if series[i].Step == step {
			series[i] = pt
			r.TimeSeriesMetrics[key] = series
			return
		}
	}
	r.TimeSeriesMetrics[key] = append(series, pt)
}

// LogSummaryMetric sets the final converged summary metric for key (independent of time series).
func (r *ExperimentRun) LogSummaryMetric(key string, value float64) {
	if r.SummaryMetrics == nil {
		r.SummaryMetrics = make(map[string]float64)
	}
	r.SummaryMetrics[key] = value
}

// NewTurnEvent constructs a TurnEvent stamped with both UTC wall time and CLOCK_UPTIME_RAW.
func NewTurnEvent(name string, attrs map[string]any) TurnEvent {
	mono, _ := xnu.MonotonicUptime()
	return TurnEvent{
		Name:        name,
		Timestamp:   time.Now().UTC(),
		MonotonicNs: mono.Nanoseconds(),
		Attributes:  attrs,
	}
}
