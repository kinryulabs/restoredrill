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
	parts := []any{
		d.Source.Type, source.WithoutPassword(d.Source.Repo), d.Source.Host, d.Source.Path, d.Source.DatedBy, d.MaxAge,
		sorted(d.Source.Tags), sorted(d.Source.Include),
		d.Source.Command, d.Source.TimeCommand, d.Loaded,
	}
	// Added later. They only count when set, or an update would void every earlier result.
	if d.SampleBytes > 0 {
		parts = append(parts, "sample")
	}
	if d.Source.OneJob {
		parts = append(parts, "one_job")
	}
	if d.Source.OlderThan > 0 {
		parts = append(parts, "older_than", d.Source.OlderThan)
	}
	return hash(parts)
}

// backup identifies which files a drill gets to see, whatever it does with them.
func backup(d *model.Drill) (string, error) {
	s := d.Source
	s.Repo = source.WithoutPassword(s.Repo)
	s.Tags, s.Include = slices.Sorted(slices.Values(s.Tags)), slices.Sorted(slices.Values(s.Include))
	return hash([]any{s.Type, s.Repo, s.Host, s.Path, s.Tags, s.Include, s.Command, s.TimeCommand, s.EnvFile, s.OneJob, s.OlderThan})
}

func hash(parts []any) (string, error) {
	text, err := json.Marshal(parts)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(text)
	return hex.EncodeToString(sum[:8]), nil
}
