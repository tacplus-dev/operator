package helm

import (
	"bytes"
	"testing"
)

func TestDevChartDoesNotClaimReleaseLine(t *testing.T) {
	for _, tt := range []struct{ lock, expected string }{{"", "dev"}, {"1.1", "1-1"}} {
		g := New("1-1", tt.lock, nil, nil, nil)
		charts := &Charts{Files: map[string][]byte{}}
		if err := g.addChartYAML(charts, nil); err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(charts.Files["Chart.yaml"], []byte("appVersion: \""+tt.expected+"\"")) {
			t.Errorf("expected chart line %q", tt.expected)
		}
	}
}
