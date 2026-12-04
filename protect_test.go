package main

import "testing"

func TestBanListHas(t *testing.T) {
	var bans banList
	if bans.has("203.0.113.9") {
		t.Fatal("an unloaded list should ban nobody")
	}

	bans.set([]string{"203.0.113.9", " 2001:db8::1 ", "not-an-ip", ""})

	tests := []struct {
		ip   string
		want bool
	}{
		{"203.0.113.9", true},
		{"::ffff:203.0.113.9", true}, // IPv4 written as an IPv4-mapped IPv6 address
		{"2001:db8::1", true},
		{"2001:0db8:0000:0000:0000:0000:0000:0001", true}, // the form PocketBase's RealIP() returns
		{"2001:DB8:0:0:0:0:0:1", true},
		{"203.0.113.10", false},
		{"2001:db8::2", false},
		{"", false},
		{"not-an-ip", false},
	}
	for _, tt := range tests {
		if got := bans.has(tt.ip); got != tt.want {
			t.Errorf("has(%q) = %v, want %v", tt.ip, got, tt.want)
		}
	}

	bans.set(nil)
	if bans.has("203.0.113.9") {
		t.Error("an emptied list should ban nobody")
	}
}
