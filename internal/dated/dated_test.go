package dated

import (
	"testing"
	"time"
)

func TestTimes(t *testing.T) {
	day := func(h, m, s int) time.Time { return time.Date(2026, 12, 28, h, m, s, 0, time.UTC) }
	for name, want := range map[string]time.Time{
		"shop-2026-12-28.sql":                                  day(0, 0, 0),
		"shop_20261228.sql.gz":                                 day(0, 0, 0),
		"shop_2026-12-28_04h05m.Monday.sql.gz":                 day(4, 5, 0),
		"shop-20261228040506.sql":                              day(4, 5, 6),
		"immich-db-backup-20261228T020000-v2.1-pg14.19.sql.gz": day(2, 0, 0),
		"shop-28.12.2026.sql":                                  day(0, 0, 0),
		"shop-12-28-2026.sql":                                  day(0, 0, 0),
		"2025-01-01/shop-2026-12-28T04:05:06Z.sql":             day(4, 5, 6),
		"shop-2026-12-28-123456789.sql":                        day(0, 0, 0),
		"shop-1798430706.sql":                                  time.Unix(1798430706, 0).UTC(),
		"shop-1798430706123.sql":                               time.Unix(1798430706, 0).UTC(),
	} {
		if got := Times([]string{name}); len(got) != 1 || !got[0].Equal(want) {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
	for _, names := range [][]string{
		{"shop.sql"}, {"shop-2026-13-28.sql"}, {"shop-2026-02-30.sql"}, {"shop-120261228.sql"}, {"shop-2026122.sql"},
		{"shop-05-06-2026.sql"}, // May or June
		{"shop-2026-12-28.sql", "shop-latest.sql"},
		{"shop-2026.12-28.sql"},
	} {
		if got := Times(names); got != nil {
			t.Errorf("%v: %v", names, got)
		}
	}
	if got := Times([]string{"a-05-12-2026.sql", "a-28-12-2026.sql"}); len(got) != 2 || !got[1].After(got[0]) || got[0].Month() != 12 {
		t.Error(got)
	}
}
