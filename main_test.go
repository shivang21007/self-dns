package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadZoneAndLookupARecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "records.json")
	data := `{
		"ttl": 60,
		"records": [
			{"name": "example.local", "type": "A", "value": "127.0.0.1"},
			{"name": "www.example.local", "type": "CNAME", "value": "example.local"}
		]
	}`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}

	z, err := loadZone(path)
	if err != nil {
		t.Fatalf("loadZone() error = %v", err)
	}

	answers, found, err := z.lookup(question{Name: "www.example.local.", Type: typeA, Class: classIN})
	if err != nil {
		t.Fatalf("lookup() error = %v", err)
	}
	if !found {
		t.Fatal("lookup() did not find CNAME name")
	}
	if len(answers) != 2 {
		t.Fatalf("lookup() answers = %d, want 2", len(answers))
	}
	if answers[0].Type != typeCNAME || answers[1].Type != typeA {
		t.Fatalf("lookup() types = %d, %d; want CNAME, A", answers[0].Type, answers[1].Type)
	}
}

func TestHandlePacketBuildsAResponse(t *testing.T) {
	z := &zone{
		defaultTTL: 60,
		records: map[string][]record{
			"example.local.": {
				{Name: "example.local.", Type: typeA, Value: "127.0.0.1", TTL: 60},
			},
		},
	}

	query := buildTestQuery(t, 0x1234, "example.local.", typeA)
	response, err := handlePacket(query, z)
	if err != nil {
		t.Fatalf("handlePacket() error = %v", err)
	}
	if got := binary.BigEndian.Uint16(response[0:2]); got != 0x1234 {
		t.Fatalf("response id = %#x, want %#x", got, 0x1234)
	}
	if got := binary.BigEndian.Uint16(response[6:8]); got != 1 {
		t.Fatalf("answer count = %d, want 1", got)
	}
}

func TestSampleRecordsFileLoads(t *testing.T) {
	z, err := loadZone("records.json")
	if err != nil {
		t.Fatalf("loadZone(records.json) error = %v", err)
	}
	answers, found, err := z.lookup(question{Name: "chetananeja.com.", Type: typeA, Class: classIN})
	if err != nil {
		t.Fatalf("lookup() error = %v", err)
	}
	if !found || len(answers) != 1 {
		t.Fatalf("lookup() found = %v, answers = %d; want one answer", found, len(answers))
	}
}

func buildTestQuery(t *testing.T, id uint16, name string, qtype uint16) []byte {
	t.Helper()

	var buf bytes.Buffer
	writeUint16(&buf, id)
	writeUint16(&buf, 0x0100)
	writeUint16(&buf, 1)
	writeUint16(&buf, 0)
	writeUint16(&buf, 0)
	writeUint16(&buf, 0)
	if err := writeName(&buf, name); err != nil {
		t.Fatal(err)
	}
	writeUint16(&buf, qtype)
	writeUint16(&buf, classIN)
	return buf.Bytes()
}
