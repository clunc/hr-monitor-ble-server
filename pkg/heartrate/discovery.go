package heartrate

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/godbus/dbus/v5"
	"tinygo.org/x/bluetooth"
)

// scanWithCleanup releases discovery even when tinygo returns early after a
// BlueZ error or an unexpected Discovering=false signal. In those paths its
// local cancel channel is cleared without StopDiscovery, so StopScan cannot
// release the session and every later StartDiscovery fails with InProgress.
// Only call this under sessionLock: cleanup must finish before the next scan.
func scanWithCleanup(adapter *bluetooth.Adapter, id string, callback func(*bluetooth.Adapter, bluetooth.ScanResult)) error {
	err := adapter.Scan(callback)
	// Scan has returned; clear local state left by setup failures as well.
	_ = adapter.StopScan()
	if cleanupErr := releaseDiscovery(id); cleanupErr != nil {
		log.Warnf("Release BLE discovery session: %v", cleanupErr)
	}
	return err
}

func releaseDiscovery(id string) error {
	// tinygo uses this shared connection too. A new connection (or bluetoothctl)
	// cannot release our session: BlueZ keys ownership by D-Bus sender. Keeping
	// other senders' sessions intact lets the rowing and Fitbit gateways run.
	bus, err := dbus.SystemBus()
	if err != nil {
		return err
	}
	adapter := bus.Object("org.bluez", dbus.ObjectPath("/org/bluez/"+id))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err = adapter.CallWithContext(ctx, "org.bluez.Adapter1.StopDiscovery", 0).Err
	var busErr dbus.Error
	if errors.As(err, &busErr) && busErr.Name == "org.bluez.Error.Failed" && busErr.Error() == "No discovery started" {
		err = nil // Normal Scan/StopScan already released the session.
	}
	// tinygo v0.15.0 calls this without its required a{sv} argument on exit,
	// which BlueZ rejects with UnknownMethod. An empty dictionary clears it.
	filterErr := adapter.CallWithContext(ctx, "org.bluez.Adapter1.SetDiscoveryFilter", 0, map[string]dbus.Variant{}).Err
	if err != nil {
		return fmt.Errorf("stop discovery: %w", err)
	}
	if filterErr != nil {
		return fmt.Errorf("clear discovery filter: %w", filterErr)
	}
	return nil
}
