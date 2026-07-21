// Package netutil provides small network-interface helpers shared by the
// SSDP client (internal/discovery) and SSDP server (internal/ssdp) roles.
//
// The motivating problem: on multi-homed hosts (very common on macOS —
// Wi-Fi + Ethernet + one or more VPN utun interfaces), the kernel's choice
// of default route/interface for multicast traffic is frequently NOT the
// LAN interface the DLNA renderer lives on. Binding sockets to an
// explicitly named interface's IPv4 address sidesteps that guesswork.
package netutil

import (
	"fmt"
	"net"
)

// ResolveInterface finds a network interface by name and returns it along
// with its first usable IPv4 address.
func ResolveInterface(name string) (*net.Interface, net.IP, error) {
	iface, err := net.InterfaceByName(name)
	if err != nil {
		return nil, nil, fmt.Errorf("interface %q not found (available: %v): %w", name, ListInterfaces(), err)
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return nil, nil, fmt.Errorf("list addresses for interface %q: %w", name, err)
	}
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip == nil || ip.To4() == nil {
			continue
		}
		return iface, ip.To4(), nil
	}
	return nil, nil, fmt.Errorf("interface %q has no IPv4 address assigned", name)
}

// ListInterfaces returns the names of all up, non-loopback interfaces —
// used to make "interface not found" errors immediately actionable
// (e.g. on macOS: en0, en1, ...).
func ListInterfaces() []string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var names []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		names = append(names, iface.Name)
	}
	return names
}
