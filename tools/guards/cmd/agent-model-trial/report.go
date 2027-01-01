package main

import (
	"fmt"
	"io"
	"strings"
)

type taskName struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// report is the whole result, printed as one JSON line after the table.
type report struct {
	Date    string        `json:"date"`
	Agent   string        `json:"agent"`
	Repeats int           `json:"repeats"`
	Tasks   []taskName    `json:"tasks"`
	Models  []modelResult `json:"models"`
	Proofs  []string      `json:"proofs"`
	Missing []string      `json:"missing,omitempty"`
}

type modelResult struct {
	Model       string    `json:"model"`
	Stated      string    `json:"statedVersion,omitempty"`
	Version     string    `json:"version"`
	Solved      int       `json:"solved"`
	Measured    int       `json:"measured"`
	NotMeasured int       `json:"notMeasured"`
	MeanSeconds float64   `json:"meanSeconds"`
	CostUSD     *float64  `json:"costUSD"` // null where an answer named no cost
	Runs        []outcome `json:"runs"`
}

// sum takes time and cost of the measured runs only, as the share does.
func (m *modelResult) sum() {
	var seconds, cost float64
	known := true
	reported := ""
	for _, r := range m.Runs {
		if r.Usage.Reported != "" {
			reported = r.Usage.Reported
		}
		if r.Result == notMeasured {
			m.NotMeasured++
			continue
		}
		m.Measured++
		if r.Result == solved {
			m.Solved++
		}
		seconds += r.Seconds
		cost += r.Usage.CostUSD
		known = known && !r.Usage.CostUnknown
	}
	if m.Measured > 0 {
		m.MeanSeconds = seconds / float64(m.Measured)
		if known {
			m.CostUSD = &cost
		}
	}
	// An answer that only repeats the gateway's own name for the model gives no version.
	switch {
	case reported != "" && reported != m.Model:
		m.Version = reported
	case m.Stated != "":
		m.Version = m.Stated + " (stated)"
	default:
		m.Version = "not reported"
	}
}

func (m modelResult) firstUnmeasured() string {
	for _, r := range m.Runs {
		if r.Result == notMeasured {
			return r.Why
		}
	}
	return ""
}

func (r report) markdown(w io.Writer) {
	_, _ = fmt.Fprintf(w, "## Models of the agent workspace, measured on %s\n\n", r.Date)
	_, _ = fmt.Fprintf(w, "Coding agent: %s. Each task was run %d times with each model.\n\n", cell(r.Agent), r.Repeats)
	_, _ = fmt.Fprintln(w, "| Model | Version | Tasks solved | Mean time | Cost | Not measured |")
	_, _ = fmt.Fprintln(w, "|---|---|---|---|---|---|")
	for _, m := range r.Models {
		share, mean, cost := "not measured", "not measured", "not measured"
		if m.Measured > 0 {
			share = fmt.Sprintf("%.0f %% (%d of %d)", 100*float64(m.Solved)/float64(m.Measured), m.Solved, m.Measured)
			mean = fmt.Sprintf("%.0f s", m.MeanSeconds)
			cost = "unknown"
			if m.CostUSD != nil {
				cost = fmt.Sprintf("%.4f USD", *m.CostUSD)
			}
		}
		_, _ = fmt.Fprintf(w, "| %s | %s | %s | %s | %s | %d |\n", m.Model, cell(m.Version), share, mean, cost, m.NotMeasured)
	}

	head, rule := "\n| Task |", "|---|"
	for _, m := range r.Models {
		head += " " + m.Model + " |"
		rule += "---|"
	}
	_, _ = fmt.Fprintf(w, "%s\n%s\n", head, rule)
	for _, k := range r.Tasks {
		row := fmt.Sprintf("| %s: %s |", k.ID, cell(k.Title))
		for _, m := range r.Models {
			good, measured := 0, 0
			for _, o := range m.Runs {
				if o.Task != k.ID || o.Result == notMeasured {
					continue
				}
				measured++
				if o.Result == solved {
					good++
				}
			}
			row += fmt.Sprintf(" %d of %d |", good, measured)
		}
		_, _ = fmt.Fprintln(w, row)
	}
	_, _ = fmt.Fprintln(w)
}

func (r report) closing(w io.Writer) {
	for _, p := range r.Proofs {
		_, _ = fmt.Fprintf(w, "- Proven: %s.\n", p)
	}
	for _, p := range r.Missing {
		_, _ = fmt.Fprintf(w, "- Missing: %s.\n", p)
	}
	_, _ = fmt.Fprintln(w)
}

// cell keeps text from outside in one cell of the table.
func cell(s string) string {
	return strings.ReplaceAll(strings.Join(strings.Fields(s), " "), "|", "\\|")
}
