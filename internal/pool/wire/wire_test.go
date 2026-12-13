package wire

import (
	"strings"
	"testing"
)

func TestSanitizeDropsAndCleans(t *testing.T) {
	sha := strings.Repeat("a", 64)
	s := Status{
		Name: "laptop\x1b[31m\nx-songbird-reason: evil", Class: "superserver", Slots: 0, InFlight: -3,
		MemoryBytes: -1, CPU: strings.Repeat("é", 200),
		Models: []ModelStatus{
			{Name: "good", SHA256: sha, State: StateReady, Error: "line1\r\nline2"},
			{Name: "bad name!", SHA256: sha, State: StateReady},
			{Name: "good2", SHA256: "XYZ", State: StateReady},
			{Name: "good3", SHA256: sha, State: "exploded"},
		},
	}
	s.Sanitize()
	if strings.ContainsAny(s.Name, "\x1b\n\r") || len(s.Name) > MaxText {
		t.Errorf("name = %q", s.Name)
	}
	if s.Class != ClassServer || s.Slots != 1 || s.InFlight != 0 || s.MemoryBytes != 0 || len(s.CPU) > MaxText {
		t.Errorf("status = %+v", s)
	}
	if len(s.Models) != 1 || s.Models[0].Name != "good" || strings.ContainsAny(s.Models[0].Error, "\r\n") {
		t.Errorf("models = %+v", s.Models)
	}
	if !ValidMachineID("m-0123456789ab") || ValidMachineID("m-XYZ") {
		t.Error("machine id")
	}
}
