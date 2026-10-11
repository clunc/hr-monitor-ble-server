package heartrate

import (
	"testing"
	"time"
)

// The label a gateway stamps on its beats is a contract key: consumers look up
// `hr_polar_h10_bpm`, so a label that drifts to `polar-h10-d812c321` makes the
// strap invisible downstream rather than merely oddly named. It must survive a
// /connect?mac=, which blanks the configured target name.
func TestSourceLabel(t *testing.T) {
	for _, tc := range []struct {
		name       string
		source     string
		target     string
		deviceName string
		want       string
	}{
		{"nothing connected keeps the configured label",
			"polar-h10", "Polar H10", "", "polar-h10"},
		{"device matching the configured name keeps the label",
			"polar-h10", "Polar H10", "Polar H10 D812C321", "polar-h10"},
		{"connect by mac blanks the target but the device is still ours",
			"polar-h10", "", "Polar H10 D812C321", "polar-h10"},
		{"connect by mac to a different strap takes the device's own name",
			"polar-h10", "", "Charge 6", "charge-6"},
		// Pre-existing, unchanged here: an explicit ?name= retarget makes the new
		// strap BE the configured target, so the boot label is kept. That is what
		// lets HR_SOURCE name a gateway something of its own ("strap-a"), and it
		// is also how a name-retarget can still inherit it — see README.
		{"retargeting by name keeps the configured label",
			"polar-h10", "Charge 6", "Charge 6", "polar-h10"},
		{"a longer model is not claimed by a shorter configured label",
			"polar-h1", "", "Polar H10 D812C321", "polar-h10-d812c321"},
		{"an unnamed device falls back to the configured label",
			"polar-h10", "", "", "polar-h10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hrm := &HeartRateMonitor{source: tc.source, deviceName: tc.deviceName}
			hrm.config.TargetDeviceName = tc.target
			if got := hrm.SourceLabel(); got != tc.want {
				t.Errorf("SourceLabel() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestConnectedDurationRequiresLiveSubscription(t *testing.T) {
	hrm := NewHeartRateMonitor(Config{})
	hrm.connectedAt = time.Now().Add(-24 * time.Hour)
	if got := hrm.Status(); got.Link != "idle" || got.Connected != 0 {
		t.Fatalf("idle gateway reports an active link: %+v", got)
	}
	hrm.state, hrm.gotData = Subscribed, true
	if got := hrm.Status(); got.Link != "connected" || got.Connected < 24*time.Hour.Seconds() {
		t.Fatalf("live link lost its duration: %+v", got)
	}
}
