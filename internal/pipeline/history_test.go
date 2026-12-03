package pipeline

import (
	"testing"

	"github.com/openaccountants/firefly-iii-ai-categorize/internal/classifier"
)

func TestCategoryHistoryConfidence(t *testing.T) {
	coffee := classifier.HistoricalEntry{CategoryName: "Coffee"}
	rideshare := classifier.HistoricalEntry{CategoryName: "Rideshare"}
	assumed := classifier.HistoricalEntry{CategoryName: "Rideshare", UncertainCategory: true}
	for _, tc := range []struct {
		name     string
		history  []classifier.HistoricalEntry
		category string
		count    int
	}{
		{"one confident match", []classifier.HistoricalEntry{coffee}, "Coffee", 1},
		{"only assumptions", []classifier.HistoricalEntry{assumed, assumed}, "", 0},
		{"confident match alongside an assumption", []classifier.HistoricalEntry{assumed, coffee}, "Coffee", 1},
		{"conflicting confident entries", []classifier.HistoricalEntry{coffee, coffee, rideshare}, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			category, count := tryHistoryMatch(tc.history)
			if category != tc.category || count != tc.count {
				t.Fatalf("tryHistoryMatch returned (%q, %d), want (%q, %d)", category, count, tc.category, tc.count)
			}
		})
	}
}
