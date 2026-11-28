package naslog

import "testing"

// A failed start logs its last error after the writer closed; that must not
// panic (it once hid a startup error).
func TestWriteAfterCloseIsDropped(t *testing.T) {
	w, err := NewWriter(t.TempDir(), "service", "pod/boot")
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	if n, err := w.Write([]byte("late\n")); n != 5 || err != nil {
		t.Fatalf("write after close: %d %v", n, err)
	}
	w.Close() // idempotent
}
