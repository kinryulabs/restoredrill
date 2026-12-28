package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"

	"github.com/kinryulabs/undisaster/internal/model"
	"github.com/kinryulabs/undisaster/internal/source"
)

// fingerprint identifies what a drill proves: which backup, how fresh, and by which recipe.
// Where the password is kept does not matter to that.
func fingerprint(d *model.Drill) (string, error) {
	sorted := func(list []string) []string { return slices.Sorted(slices.Values(list)) }
	// Maps are written in key order, so the same drill always gives the same text.
	text, err := json.Marshal([]any{
		d.Source.Type, source.WithoutPassword(d.Source.Repo), d.Source.Host, d.Source.Path, d.Source.DatedBy, d.MaxAge,
		sorted(d.Source.Tags), sorted(d.Source.Include),
		d.Source.Command, d.Source.TimeCommand, d.Loaded, d.SampleBytes > 0, d.Source.OlderThan,
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(text)
	return hex.EncodeToString(sum[:8]), nil
}
