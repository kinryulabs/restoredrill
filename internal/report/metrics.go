package report

import (
	"bufio"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

var label = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

// Metrics writes where every drill stands in Prometheus' text format, for the
// textfile collector of its node exporter. Names from other machines may hold anything.
func Metrics(w io.Writer, states []State, now time.Time) error {
	b := bufio.NewWriter(w)
	metric := func(name, help string, value func(State) (float64, bool)) {
		fmt.Fprintf(b, "# HELP undisaster_%s %s\n# TYPE undisaster_%s gauge\n", name, help, name)
		for _, s := range states {
			if v, ok := value(s); ok {
				fmt.Fprintf(b, "undisaster_%s{drill=\"%s\"} %g\n", name, label.Replace(clean(s.Drill.Name)), v)
			}
		}
	}
	truth := func(yes bool) float64 {
		if yes {
			return 1
		}
		return 0
	}
	last := func(f func(model.Result) float64) func(State) (float64, bool) {
		return func(s State) (float64, bool) {
			if s.Last == nil {
				return 0, false
			}
			return f(*s.Last), true
		}
	}
	metric("proven", "1 when the backup came back in the last drill, and that was not too long ago.", func(s State) (float64, bool) {
		return truth(answerFor(s).Class == "yes"), true
	})
	metric("failed", "1 when the last drill found the backup not good enough.", func(s State) (float64, bool) {
		return truth(s.Last != nil && s.Last.Status == model.Fail), true
	})
	metric("last_run_timestamp_seconds", "When the last drill started.", last(func(r model.Result) float64 { return float64(r.Started.Unix()) }))
	metric("last_pass_timestamp_seconds", "When the last drill that passed started.", func(s State) (float64, bool) {
		if s.LastPass == nil {
			return 0, false
		}
		return float64(s.LastPass.Started.Unix()), true
	})
	metric("restore_seconds", "How long the restore took in the last drill.", last(func(r model.Result) float64 { return r.RestoreSeconds }))
	metric("restored_bytes", "How much the last drill restored.", last(func(r model.Result) float64 { return float64(r.RestoredBytes) }))
	return b.Flush()
}
