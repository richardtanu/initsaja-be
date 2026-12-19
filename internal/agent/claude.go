package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/anthropics/anthropic-sdk-go/v2/toolrunner"

	"github.com/richardtanu/initsaja-be/internal/store"
)

// Request describes one agent run.
type Request struct {
	Run store.AgentRun
	// Datasets the run should start from (new upload, or picked by the user).
	// Empty means the agent chooses from everything in scope.
	Focus []DatasetSummary
}

// Result is what the worker stores on the run.
type Result struct {
	Report       string // Markdown
	InputTokens  int64
	OutputTokens int64
}

// Analyzer runs the agent. ClaudeAnalyzer is the real one; tests use a fake.
type Analyzer interface {
	Model() string
	Analyze(ctx context.Context, tools *Tools, req Request) (Result, error)
}

type ClaudeConfig struct {
	Model          string // default claude-opus-5-5
	Effort         string // low | medium | high | xhigh | max
	ReportLanguage string
	MaxIterations  int
}

type ClaudeAnalyzer struct {
	client anthropic.Client
	cfg    ClaudeConfig
}

// NewClaudeAnalyzer reads ANTHROPIC_API_KEY from the environment. The SDK
// retries 429 and 5xx responses with backoff; River's per-queue worker limit
// caps how many runs call Claude at once.
func NewClaudeAnalyzer(cfg ClaudeConfig, opts ...option.RequestOption) *ClaudeAnalyzer {
	if cfg.Model == "" {
		cfg.Model = "claude-opus-5-5"
	}
	if cfg.Effort == "" {
		cfg.Effort = "high"
	}
	if cfg.ReportLanguage == "" {
		cfg.ReportLanguage = "English"
	}
	if cfg.MaxIterations == 0 {
		cfg.MaxIterations = 30
	}
	opts = append([]option.RequestOption{option.WithMaxRetries(5), option.WithRequestTimeout(5 * time.Minute)}, opts...)
	return &ClaudeAnalyzer{client: anthropic.NewClient(opts...), cfg: cfg}
}

func (c *ClaudeAnalyzer) Model() string { return c.cfg.Model }

const systemPrompt = `You are the analyst inside initsaja, a product that reads a company's data from every department (POS sales, operations, HR, finance, marketing) and tells the owner what needs attention.

You work only through the tools you are given. They read this company's data and nothing else. Datasets come from uploaded spreadsheets, so column names are whatever the company used; work out what each column means from its name, type and sample values, and say so when you are unsure.

How to work:
- Start with list_datasets, then describe_dataset on the ones that matter. Use query_dataset and compare_periods for every number you report; never estimate a figure you could query.
- Look for what an owner would act on: drops or spikes against the previous period, outliers by store, product, person or channel, costs growing faster than revenue, missing or suspicious data. Connect departments when the data allows it.
- Call save_finding once per finding that deserves the owner's attention, usually 1 to 6 per run. Each needs the numbers and the query behind it. Do not save trivia.
- If the data is too thin to judge, say that plainly instead of inventing a finding.

Your final message is the report shown to the owner, in Markdown: a short title line starting with "# ", a two to four sentence summary, then the key points with their numbers, then what to check next. Keep it under 400 words. Write amounts in the currency the data uses (Rupiah as "Rp 1.250.000" when the sheet is in IDR).`

func (c *ClaudeAnalyzer) Analyze(ctx context.Context, tools *Tools, req Request) (Result, error) {
	runnerTools, err := c.buildTools(tools)
	if err != nil {
		return Result{}, err
	}

	runner := c.client.Beta.Messages.NewToolRunner(runnerTools, anthropic.BetaToolRunnerParams{
		BetaMessageNewParams: anthropic.BetaMessageNewParams{
			Model:     c.cfg.Model,
			MaxTokens: 16000,
			System: []anthropic.BetaTextBlockParam{{
				Text:         systemPrompt + "\n\nWrite the report in " + c.cfg.ReportLanguage + " unless the user's question is in another language; then answer in that language.",
				CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
			}},
			OutputConfig: anthropic.BetaOutputConfigParam{Effort: anthropic.BetaOutputConfigEffort(c.cfg.Effort)},
			// Server-side fallback: if a safety classifier declines the
			// request, the API re-serves it on a fallback model in the same call.
			Betas:     []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01},
			Fallbacks: anthropic.BetaFallbacksParamOfDefault(),
			Messages: []anthropic.BetaMessageParam{
				anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(taskPrompt(req))),
			},
		},
		MaxIterations: c.cfg.MaxIterations,
	})

	var res Result
	var last *anthropic.BetaMessage
	for msg, err := range runner.All(ctx) {
		if err != nil {
			return res, fmt.Errorf("claude: %w", err)
		}
		res.InputTokens += msg.Usage.InputTokens + msg.Usage.CacheCreationInputTokens + msg.Usage.CacheReadInputTokens
		res.OutputTokens += msg.Usage.OutputTokens
		last = msg
	}
	if last == nil {
		return res, errors.New("claude: no response")
	}
	switch last.StopReason {
	case anthropic.BetaStopReasonRefusal:
		return res, fmt.Errorf("claude declined the request (%s)", last.StopDetails.Category)
	case anthropic.BetaStopReasonToolUse:
		return res, fmt.Errorf("agent hit the %d-step limit before finishing", c.cfg.MaxIterations)
	}
	var text []string
	for _, block := range last.Content {
		if b, ok := block.AsAny().(anthropic.BetaTextBlock); ok {
			text = append(text, b.Text)
		}
	}
	res.Report = strings.TrimSpace(strings.Join(text, "\n\n"))
	if res.Report == "" {
		return res, errors.New("claude returned no report text")
	}
	return res, nil
}

func taskPrompt(req Request) string {
	var b strings.Builder
	switch req.Run.Trigger {
	case store.TriggerNewData:
		b.WriteString("New data was just uploaded. Check it for anything the owner should know, comparing with earlier data where possible.\n")
	case store.TriggerScheduled:
		b.WriteString("Write the regular cross-department report.\n")
	default:
		b.WriteString("A user asked for an analysis.\n")
	}
	if req.Run.Question != nil && *req.Run.Question != "" {
		b.WriteString("\nTheir question: " + *req.Run.Question + "\n")
	}
	if req.Run.Department != nil && *req.Run.Department != "" {
		b.WriteString("\nFocus on the " + *req.Run.Department + " department.\n")
	}
	if len(req.Focus) > 0 {
		j, _ := json.Marshal(req.Focus)
		b.WriteString("\nStart with these datasets:\n" + string(j) + "\n")
	}
	b.WriteString("\nToday is " + time.Now().Format("2006-01-02") + ".")
	return b.String()
}

func jsonResult(v any, err error) (anthropic.BetaToolResultBlockParamContentUnion, error) {
	if err != nil {
		// Returning the error lets the runner send it back as an is_error
		// tool result, so Claude can correct its call.
		return anthropic.BetaToolResultBlockParamContentUnion{}, err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return anthropic.BetaToolResultBlockParamContentUnion{}, err
	}
	return anthropic.BetaToolResultBlockParamContentUnion{OfText: &anthropic.BetaTextBlockParam{Text: string(b)}}, nil
}

func (c *ClaudeAnalyzer) buildTools(t *Tools) ([]anthropic.BetaTool, error) {
	var out []anthropic.BetaTool
	add := func(tool anthropic.BetaTool, err error) error {
		if err != nil {
			return err
		}
		out = append(out, tool)
		return nil
	}
	if err := add(toolrunner.NewBetaToolFromJSONSchema("list_datasets",
		"List the datasets (uploaded sheets) this company has, with department, row count and columns.",
		func(ctx context.Context, in ListDatasetsInput) (anthropic.BetaToolResultBlockParamContentUnion, error) {
			return jsonResult(t.ListDatasets(ctx, in))
		})); err != nil {
		return nil, err
	}
	if err := add(toolrunner.NewBetaToolFromJSONSchema("describe_dataset",
		"Profile one dataset: per column, min/max/sum/avg for numbers, date range for dates, distinct count and top values for text, plus 5 sample rows.",
		func(ctx context.Context, in DescribeDatasetInput) (anthropic.BetaToolResultBlockParamContentUnion, error) {
			return jsonResult(t.DescribeDataset(ctx, in))
		})); err != nil {
		return nil, err
	}
	if err := add(toolrunner.NewBetaToolFromJSONSchema("query_dataset",
		"Aggregate a dataset: metrics (sum/avg/min/max/count) grouped by columns and/or a date bucket, with filters. Returns at most 200 rows.",
		func(ctx context.Context, in QueryInput) (anthropic.BetaToolResultBlockParamContentUnion, error) {
			return jsonResult(t.QueryDataset(ctx, in))
		})); err != nil {
		return nil, err
	}
	if err := add(toolrunner.NewBetaToolFromJSONSchema("compare_periods",
		"Compare one metric between two date ranges (for example this month vs last month) and return the change and % change.",
		func(ctx context.Context, in ComparePeriodsInput) (anthropic.BetaToolResultBlockParamContentUnion, error) {
			return jsonResult(t.ComparePeriods(ctx, in))
		})); err != nil {
		return nil, err
	}
	if err := add(toolrunner.NewBetaToolFromJSONSchema("save_finding",
		"Save a finding for the owner: an insight or alert with severity, the numbers behind it, and a suggested action.",
		func(ctx context.Context, in SaveFindingInput) (anthropic.BetaToolResultBlockParamContentUnion, error) {
			f, err := t.SaveFinding(ctx, in)
			if err != nil {
				return jsonResult(nil, err)
			}
			return jsonResult(map[string]any{"saved": true, "finding_id": f.ID}, nil)
		})); err != nil {
		return nil, err
	}
	return out, nil
}
