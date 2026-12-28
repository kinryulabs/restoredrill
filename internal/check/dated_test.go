package check

import (
	"path"
	"testing"
	"time"

	"github.com/kinryulabs/undisaster/internal/model"
)

func TestNewestByName(t *testing.T) {
	for name, tc := range map[string]struct {
		files   []string // each an hour newer than the one before
		pattern string
		want    string
		dated   bool
	}{
		"copied in any order":     {[]string{"d/shop-2026-12-28.sql", "d/shop-2026-12-23.sql"}, "d/shop-*.sql", "d/shop-2026-12-28.sql", true},
		"dates in folders":        {[]string{"2026-12-28/shop.sql", "2026-12-23/shop.sql"}, "*/shop.sql", "2026-12-28/shop.sql", true},
		"twice a day":             {[]string{"shop-2026-12-28-1800.sql", "shop-2026-12-28-0600.sql"}, "shop-*.sql", "shop-2026-12-28-1800.sql", true},
		"one without a date":      {[]string{"shop-2026-12-28.sql", "shop-latest.sql"}, "shop-*.sql", "shop-latest.sql", false},
		"the pattern has the day": {[]string{"old-2020-01-01/a.sql", "old-2020-01-01/b.sql"}, "old-2020-01-01/*.sql", "old-2020-01-01/b.sql", false},
		"no pattern":              {[]string{"shop-2020-01-01.sql"}, "shop-2020-01-01.sql", "shop-2020-01-01.sql", false},
		"only one":                {[]string{"shop-2020-01-01.sql"}, "shop-*.sql", "shop-2020-01-01.sql", true},
	} {
		env := newEnv(t)
		for i, f := range tc.files {
			put(t, env, f, "x", snapTime.Add(time.Duration(i)*time.Hour))
		}
		got, at, err := ResolveDated(env.Root, tc.pattern)
		if err != nil || got != path.Join(env.Root, tc.want) || at.IsZero() == tc.dated {
			t.Errorf("%s: %s, %v, %v", name, got, at, err)
		}
	}
}

func TestFilesDatedByName(t *testing.T) {
	env := newEnv(t)
	put(t, env, "d/shop-2026-01-02.archive", "x", snapTime.Add(-time.Hour))
	c := model.Check{Type: "files", Path: "d/shop-*.archive", MinFiles: 1, Newest: model.Duration(48 * time.Hour)}
	want(t, run(env, c), model.Error, "in its name")
	put(t, env, "d/shop-"+snapTime.Format("2006-01-02")+".archive", "x", snapTime.Add(-2*time.Hour))
	want(t, run(env, c), model.Pass, "")
}
