package estimate

import "testing"

func TestMib(t *testing.T) {
	for mi, want := range map[int64]string{512: "512Mi", 1024: "1Gi", 1280: "1.25Gi", 1300: "1300Mi", 4608: "4.5Gi", 102400: "100Gi", 131072: "128Gi"} {
		if got := mib(mi << 20); got != want {
			t.Errorf("mib(%dMi) = %s, want %s", mi, got, want)
		}
	}
}
