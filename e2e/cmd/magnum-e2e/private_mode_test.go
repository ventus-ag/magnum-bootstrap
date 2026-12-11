package main

import (
	"reflect"
	"testing"
	"time"
)

func TestEgressReadingsKeepsTheWindow(t *testing.T) {
	log := "100 193.0.2.10\n" + // before the window
		"200 198.51.100.7\n" +
		"210 none\n" +
		"220 198.51.100.7\n" +
		"230 <html>busy</html>\n" +
		"not a reading\n" +
		"300 193.0.2.11\n" // after the window
	addrs, misses := egressReadings(log, time.Unix(150, 0), time.Unix(250, 0))
	if want := []string{"198.51.100.7"}; !reflect.DeepEqual(addrs, want) {
		t.Errorf("addresses = %v, want %v", addrs, want)
	}
	if misses != 2 {
		t.Errorf("misses = %d, want 2", misses)
	}
}

func TestEgressReadingsReportsEveryAddress(t *testing.T) {
	addrs, _ := egressReadings("200 198.51.100.7\n210 193.0.2.10\n", time.Unix(150, 0), time.Unix(250, 0))
	if want := []string{"198.51.100.7", "193.0.2.10"}; !reflect.DeepEqual(addrs, want) {
		t.Errorf("addresses = %v, want %v", addrs, want)
	}
}

func TestPrivateAddress(t *testing.T) {
	for address, want := range map[string]bool{
		"https://10.0.0.39:6443":      true,
		"https://193.228.197.91:6443": false,
		"":                            false,
	} {
		if got := privateAddress(address); got != want {
			t.Errorf("privateAddress(%q) = %v, want %v", address, got, want)
		}
	}
}

func TestServerAddrs(t *testing.T) {
	addresses := map[string]any{"net": []any{
		map[string]any{"addr": "10.0.0.5", "OS-EXT-IPS:type": "fixed"},
		map[string]any{"addr": "193.0.2.10", "OS-EXT-IPS:type": "floating"},
	}}
	if floating, fixed := serverAddrs(addresses); floating != "193.0.2.10" || fixed != "10.0.0.5" {
		t.Errorf("serverAddrs = %q, %q", floating, fixed)
	}
	if got := pickServerIP(addresses); got != "193.0.2.10" {
		t.Errorf("pickServerIP = %q, want the floating address", got)
	}
	private := map[string]any{"net": []any{map[string]any{"addr": "10.0.0.5", "OS-EXT-IPS:type": "fixed"}}}
	if floating, fixed := serverAddrs(private); floating != "" || fixed != "10.0.0.5" {
		t.Errorf("serverAddrs without a floating IP = %q, %q", floating, fixed)
	}
}
