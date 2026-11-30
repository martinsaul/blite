package proto

import (
	"bytes"
	"testing"
)

func TestProofHost(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{"wss://bellion.app/ws", "bellion.app"},
		{"wss://BELLION.APP/ws", "bellion.app"},
		{"wss://bellion.app:443/ws", "bellion.app"},
		{"https://bellion.app:443/j/CODE", "bellion.app"},
		{"wss://bellion.app:8443/ws", "bellion.app:8443"},
		{"ws://localhost:80/ws", "localhost"},
		{"http://localhost:80/ws", "localhost"},
		{"ws://localhost:8080/ws", "localhost:8080"},
		{"ws://127.0.0.1:443/ws", "127.0.0.1:443"},
		{"ws://127.0.0.1:54321/ws", "127.0.0.1:54321"},
		{"wss://[::1]:443/ws", "[::1]"},
		{"wss://[::1]/ws", "[::1]"},
		{"ws://[::1]:8080/ws", "[::1]:8080"},
		{"", ""},
	} {
		if got := ProofHost(tc.in); got != tc.want {
			t.Errorf("ProofHost(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestIDProofMessage(t *testing.T) {
	a := IDProofMessage("BELLION.APP", TJoin, "7K3QX9MD", 1700000000, "keyA")
	b := IDProofMessage("bellion.app", TJoin, "7K3QX9MD", 1700000000, "keyA")
	if !bytes.Equal(a, b) {
		t.Fatalf("host case not normalized: %q vs %q", a, b)
	}
	// Each bound field changes the signed bytes.
	if bytes.Equal(a, IDProofMessage("other.app", TJoin, "7K3QX9MD", 1700000000, "keyA")) {
		t.Fatal("host not bound")
	}
	if bytes.Equal(a, IDProofMessage("bellion.app", TCreate, "7K3QX9MD", 1700000000, "keyA")) {
		t.Fatal("type not bound")
	}
	if bytes.Equal(a, IDProofMessage("bellion.app", TJoin, "", 1700000000, "keyA")) {
		t.Fatal("room not bound")
	}
	if bytes.Equal(a, IDProofMessage("bellion.app", TJoin, "7K3QX9MD", 1700000001, "keyA")) {
		t.Fatal("idTime not bound")
	}
	if bytes.Equal(a, IDProofMessage("bellion.app", TJoin, "7K3QX9MD", 1700000000, "keyB")) {
		t.Fatal("idKey not bound")
	}
}
