// BlueZ-specific deep reset: power-cycle the local adapter through the system
// D-Bus. This is the escape from a wedged controller/BlueZ state where the
// adapter reports "Discovering: yes" but delivers no advertisements; a plain
// StopScan/Scan re-arm does not clear it (observed 2026-11-28 on a Realtek
// combo adapter).
//
// The relay runs as a user service. BlueZ's polkit policy lets an active local
// user change the adapter's Powered property, so no root/sudo helper is needed
// here. If a future policy blocks it, powerCycleAdapter returns an error and
// the watchdog leaves the process running; the HTTP feed keeps working.
package main

import (
	"fmt"
	"time"

	"github.com/godbus/dbus/v5"
)

const bluezAdapterPath = "/org/bluez/hci0"

func powerCycleAdapter() error {
	// dbus.SystemBus returns a shared connection (the Bluetooth stack uses the
	// same one); do not close it here, or a failed reset would tear down the
	// live adapter connection too.
	conn, err := dbus.SystemBus()
	if err != nil {
		return fmt.Errorf("system bus: %w", err)
	}

	obj := conn.Object("org.bluez", dbus.ObjectPath(bluezAdapterPath))
	if err := obj.SetProperty("org.bluez.Adapter1.Powered", dbus.MakeVariant(false)); err != nil {
		return fmt.Errorf("power off: %w", err)
	}
	time.Sleep(time.Second)

	var onErr error
	for attempt := 1; attempt <= 3; attempt++ {
		if onErr = obj.SetProperty("org.bluez.Adapter1.Powered", dbus.MakeVariant(true)); onErr == nil {
			time.Sleep(time.Second)
			return nil
		}
		time.Sleep(time.Second)
	}
	return fmt.Errorf("power on: %w", onErr)
}
