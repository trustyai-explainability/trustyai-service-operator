package tas

import "testing"

func TestMetricsScheduleForPython(t *testing.T) {
	cases := map[string]string{
		"":       "5s",
		"5":      "5s",
		"5s":     "5s",
		"5m":     "5m",
		"1h":     "1h",
		"1d":     "1d",
		"PT30M":  "PT30M",
		"PT15S":  "PT15S",
		"P1D":    "P1D",
		"P1DT2H": "P1DT2H",
		"P":      "5s",
		"PT":     "5s",
		"PXYZ":   "5s",
		"PT0S":   "5s",
		"P0D":    "5s",
		"PT0.5S": "5s",
		"0":      "5s",
		"bogus":  "5s",
		"500ms":  "1s",
		"1h30m":  "5400s",
		"-1":     "5s",
		"0s":     "5s",
	}
	for in, want := range cases {
		if got := metricsScheduleForPython(in); got != want {
			t.Fatalf("metricsScheduleForPython(%q)=%q want %q", in, got, want)
		}
	}
}
