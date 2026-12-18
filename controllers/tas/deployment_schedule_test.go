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
