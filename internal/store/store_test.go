package store

import "testing"

func TestPoolConfigSessionSettingsYieldToTheURL(t *testing.T) {
	const url = "postgres://u@localhost/db?sslmode=disable"
	for _, tc := range []struct{ url, workMem, tupleCost string }{
		{url, "16MB", "0"},
		{url + "&work_mem=64MB", "64MB", "0"},
		{url + "&parallel_tuple_cost=0.1", "16MB", "0.1"},
	} {
		cfg, err := poolConfig(tc.url)
		if err != nil {
			t.Fatalf("poolConfig(%q): %v", tc.url, err)
		}
		got := cfg.ConnConfig.RuntimeParams
		if got["work_mem"] != tc.workMem || got["parallel_tuple_cost"] != tc.tupleCost || got["parallel_setup_cost"] != "100" || got["search_path"] != "search,public" {
			t.Errorf("%s: session settings = %v", tc.url, got)
		}
	}
}
