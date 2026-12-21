package web

import (
	"fmt"
	"strings"
	"testing"

	"github.com/pklnx/archivum/internal/store"
)

// The device in the audit log (#184, part 2b; plan section 12, "Audit").

// TestDeviceAuditDisplay: the audit page names the device of a device's
// entry (device), and the filter group devices returns exactly the
// device.* entries. Counter-proofs: drop Device from the entry in
// handleAudit: the search entry has no device; drop "devices" from
// auditGroups: action=devices answers 400.
func TestDeviceAuditDisplay(t *testing.T) {
	f, _ := newDeviceFixture(t)
	tok := f.newDevice()
	if st := f.keyStatus(tok.access, "GET", "/api/messages?q=invoice"); st != 200 {
		t.Fatalf("search: %d", st)
	}
	f.expect("DELETE", fmt.Sprintf("/api/profile/devices/%d", tok.id), nil, 204)
	admin := f.adminFixture()
	for _, viewer := range []*authFixture{f, admin} {
		entries := auditEntries(t, viewer.expect("GET", "/api/audit?limit=500", nil, 200))
		seen := map[string]bool{}
		for _, e := range entries {
			switch e["actor"] {
			case store.ActorDevice:
				if e["device"] != "Patricks Mac" {
					t.Errorf("device entry without the device's name: %v", e)
				}
				seen[e["action"].(string)] = true
			default:
				if _, ok := e["device"]; ok {
					t.Errorf("entry with actor %v names a device: %v", e["actor"], e)
				}
			}
		}
		if !seen["message.search"] || !seen["device.sign_in"] {
			t.Errorf("device entries seen: %v", seen)
		}
		group := auditEntries(t, viewer.expect("GET", "/api/audit?action=devices&limit=500", nil, 200))
		actions := map[string]int{}
		for _, e := range group {
			a := e["action"].(string)
			if !strings.HasPrefix(a, "device.") {
				t.Errorf("action %s in the devices group", a)
			}
			actions[a]++
		}
		if actions["device.authorize"] != 1 || actions["device.sign_in"] != 1 || actions["device.revoke"] != 1 {
			t.Errorf("devices group: %v", actions)
		}
	}
}
