package files

import "testing"

func TestHashProcessingLimitCapsToCount(t *testing.T) {
	cases := []struct {
		name     string
		total    int64
		count    int
		expected int64
	}{
		{"no count keeps the total", 10, 0, 10},
		{"negative count keeps the total", 10, -1, 10},
		{"count caps the total", 10, 3, 3},
		{"count above the total keeps the total", 2, 5, 2},
		{"count equal to the total keeps the total", 4, 4, 4},
		{"empty host has nothing to process", 0, 3, 0},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := hashProcessingLimit(testCase.total, testCase.count); got != testCase.expected {
				t.Fatalf("hashProcessingLimit(%d, %d) = %d, want %d",
					testCase.total, testCase.count, got, testCase.expected)
			}
		})
	}
}
