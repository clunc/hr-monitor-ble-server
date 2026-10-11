package heartrate

import (
	"bufio"
	"errors"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"tinygo.org/x/bluetooth"
)

// Exercise the real tinygo scanner against a private D-Bus and a minimal BlueZ
// service. No host Bluetooth adapter, devices or bonds are touched.
func TestScanDiscoveryCleanup(t *testing.T) {
	path, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Fatal("dbus-daemon is required for the discovery regression test")
	}
	cmd := exec.Command(path, "--session", "--nofork", "--print-address=1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	reader := bufio.NewReader(stdout)
	address, err := reader.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	address = strings.TrimSpace(address)
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", address)
	server, err := dbus.Connect(address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	fake := &discoveryTestBlueZ{
		sessions: make(map[dbus.Sender]bool), filters: make(map[dbus.Sender]bool),
		started: make(chan struct{}, 1),
	}
	for _, iface := range []string{"org.bluez.Adapter1", "org.freedesktop.DBus.Properties"} {
		if err := server.Export(fake, "/org/bluez/hci0", iface); err != nil {
			t.Fatal(err)
		}
	}
	if err := server.Export(fake, "/", "org.freedesktop.DBus.ObjectManager"); err != nil {
		t.Fatal(err)
	}
	if reply, err := server.RequestName("org.bluez", dbus.NameFlagDoNotQueue); err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		t.Fatalf("own org.bluez: reply=%v err=%v", reply, err)
	}

	adapter := bluetooth.NewAdapter("hci0")
	if err := adapter.Enable(); err != nil {
		t.Fatal(err)
	}
	bus, err := dbus.SystemBus()
	if err != nil {
		t.Fatal(err)
	}
	owner := dbus.Sender(bus.Names()[0])
	// A second process owns an independent discovery session on the same radio.
	peer, err := dbus.Connect(address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	peerOwner := dbus.Sender(peer.Names()[0])
	fake.sessions[peerOwner] = true

	assertReleased := func(t *testing.T) {
		t.Helper()
		fake.mu.Lock()
		defer fake.mu.Unlock()
		if fake.sessions[owner] || fake.filters[owner] {
			t.Fatalf("gateway leaked discovery: session=%v filter=%v", fake.sessions[owner], fake.filters[owner])
		}
		if !fake.sessions[peerOwner] {
			t.Fatal("cleanup stopped another client's session")
		}
	}
	run := func(callback func(*bluetooth.Adapter, bluetooth.ScanResult)) <-chan error {
		done := make(chan error, 1)
		go func() { done <- scanWithCleanup(adapter, "hci0", callback) }()
		return done
	}
	await := func(t *testing.T, done <-chan error) error {
		t.Helper()
		select {
		case err := <-done:
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("scan did not terminate")
			return nil
		}
	}
	awaitStart := func(t *testing.T) {
		t.Helper()
		select {
		case <-fake.started:
		case <-time.After(5 * time.Second):
			t.Fatal("scan did not start")
		}
	}

	t.Run("busy session released before retry", func(t *testing.T) {
		fake.mu.Lock()
		fake.sessions[owner] = true
		fake.mu.Unlock()
		err := await(t, run(func(*bluetooth.Adapter, bluetooth.ScanResult) {}))
		var busErr dbus.Error
		if !errors.As(err, &busErr) || busErr.Name != "org.bluez.Error.InProgress" {
			t.Fatalf("expected original InProgress error, got %v", err)
		}
		assertReleased(t)
	})

	t.Run("unexpected scan stop releases session", func(t *testing.T) {
		done := run(func(*bluetooth.Adapter, bluetooth.ScanResult) {})
		awaitStart(t)
		// BlueZ can stop hardware discovery without forgetting its client. The
		// tinygo error path clears only its local channel in this situation.
		if err := server.Emit("/org/bluez/hci0", "org.freedesktop.DBus.Properties.PropertiesChanged",
			"org.bluez.Adapter1", map[string]dbus.Variant{"Discovering": dbus.MakeVariant(false)}, []string{}); err != nil {
			t.Fatal(err)
		}
		if err := await(t, done); err == nil {
			t.Fatal("expected unexpected-stop error")
		}
		assertReleased(t)
	})

	t.Run("next scan finds device and normal stop is idempotent", func(t *testing.T) {
		var found string
		done := run(func(a *bluetooth.Adapter, result bluetooth.ScanResult) {
			found = result.LocalName()
			_ = a.StopScan()
		})
		awaitStart(t)
		device := map[string]map[string]dbus.Variant{"org.bluez.Device1": {
			"Address":     dbus.MakeVariant("24:AC:AC:20:95:53"),
			"AddressType": dbus.MakeVariant("public"),
			"Name":        dbus.MakeVariant("Polar H10 test"),
			"UUIDs":       dbus.MakeVariant([]string{HeartRateServiceUUID}),
			"Connected":   dbus.MakeVariant(false),
		}}
		if err := server.Emit("/", "org.freedesktop.DBus.ObjectManager.InterfacesAdded",
			dbus.ObjectPath("/org/bluez/hci0/dev_24_AC_AC_20_95_53"), device); err != nil {
			t.Fatal(err)
		}
		if err := await(t, done); err != nil {
			t.Fatal(err)
		}
		if found != "Polar H10 test" {
			t.Fatalf("wrong scan result: %q", found)
		}
		if err := releaseDiscovery("hci0"); err != nil {
			t.Fatalf("repeat cleanup: %v", err)
		}
		assertReleased(t)
	})

	t.Run("cleanup failure is reported", func(t *testing.T) {
		fake.mu.Lock()
		fake.stopError = dbus.NewError("org.bluez.Error.NotReady", []interface{}{"Not ready"})
		fake.mu.Unlock()
		if err := releaseDiscovery("hci0"); err == nil {
			t.Fatal("cleanup error was hidden")
		}
	})

	// Closing the private daemon at cleanup invalidates the cached system bus.
	// Do not close the shared godbus connection directly.
}

type discoveryTestBlueZ struct {
	mu        sync.Mutex
	sessions  map[dbus.Sender]bool
	filters   map[dbus.Sender]bool
	started   chan struct{}
	stopError *dbus.Error
}

func (b *discoveryTestBlueZ) Get(iface, property string) (dbus.Variant, *dbus.Error) {
	switch property {
	case "Address":
		return dbus.MakeVariant("00:11:22:33:44:55"), nil
	case "Powered":
		return dbus.MakeVariant(true), nil
	default:
		return dbus.Variant{}, dbus.NewError("org.freedesktop.DBus.Error.UnknownProperty", nil)
	}
}

func (b *discoveryTestBlueZ) GetManagedObjects() (map[dbus.ObjectPath]map[string]map[string]dbus.Variant, *dbus.Error) {
	return map[dbus.ObjectPath]map[string]map[string]dbus.Variant{}, nil
}

func (b *discoveryTestBlueZ) StartDiscovery(sender dbus.Sender) *dbus.Error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.sessions[sender] {
		return dbus.NewError("org.bluez.Error.InProgress", []interface{}{"Operation already in progress"})
	}
	b.sessions[sender] = true
	b.started <- struct{}{}
	return nil
}

func (b *discoveryTestBlueZ) StopDiscovery(sender dbus.Sender) *dbus.Error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopError != nil {
		return b.stopError
	}
	if !b.sessions[sender] {
		return dbus.NewError("org.bluez.Error.Failed", []interface{}{"No discovery started"})
	}
	delete(b.sessions, sender)
	return nil
}

func (b *discoveryTestBlueZ) SetDiscoveryFilter(sender dbus.Sender, filter map[string]dbus.Variant) *dbus.Error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.filters[sender] = len(filter) != 0
	return nil
}
