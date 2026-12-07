package metrics

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestViewRecorder: a second record type gets its own files, which Decode
// reads by their header; arrays become numbered columns.
func TestViewRecorder(t *testing.T) {
	dir := t.TempDir()
	r := NewRecorderOf[ViewRecord](dir, "view")
	rec := ViewRecord{TimeMs: 1_700_000_000_000, Net: NetCellular, SignalDbm: -97, BattTemp: 312, Peers: 2}
	rec.RxFps[0], rec.RxFps[3], rec.FreezeMs[1] = 30, 7, 450
	r.Add(rec)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	names := Newest(dir, 5)
	if len(names) != 1 || !IsFile(names[0]) || names[0][:13] != "metrics-view-" {
		t.Fatalf("files %v", names)
	}
	b, err := os.Open(filepath.Join(dir, names[0]))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	f, err := Decode(b)
	if err != nil || len(f.Rows) != 1 {
		t.Fatalf("decode: %v, %d rows", err, len(f.Rows))
	}
	col := map[string]int64{}
	for i, fl := range f.Fields {
		col[fl.Name] = f.Rows[0][i]
	}
	for k, want := range map[string]int64{"timeMs": rec.TimeMs, "net": NetCellular, "signalDbm": -97, "battTemp": 312,
		"rxFps0": 30, "rxFps3": 7, "rxFps1": 0, "freezeMs1": 450, "peers": 2} {
		if got, ok := col[k]; !ok || got != want {
			t.Errorf("%s = %d (present %v), want %d", k, got, ok, want)
		}
	}
	if _, ok := col["rxFps"]; ok {
		t.Error("array column not numbered")
	}
}

func TestSortByTime(t *testing.T) {
	names := []string{"metrics-view-20260102-000000-1.bin", "metrics-20260101-000000-2.bin", "metrics-20260103-000000-3.bin"}
	sortByTime(names)
	want := []string{"metrics-20260101-000000-2.bin", "metrics-view-20260102-000000-1.bin", "metrics-20260103-000000-3.bin"}
	if !slices.Equal(names, want) {
		t.Fatalf("%v", names)
	}
}
