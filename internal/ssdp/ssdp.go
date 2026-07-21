// Package ssdp advertises the VIRTUAL renderer on the network. It is
// intentionally separate from internal/discovery, which speaks SSDP to
// find the REAL renderer: two independent SSDP roles running in the same
// process (client role to find the AVR, server role to announce ourselves).
package ssdp

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"time"

	"dlna-transcoding-proxy/internal/netutil"
)

const (
	multicastAddr  = "239.255.255.250:1900"
	maxAge         = 1800             // seconds, standard UPnP cache-control
	notifyInterval = 15 * time.Minute // well under maxAge
)

// Announcer advertises one virtual UPnP MediaRenderer device.
type Announcer struct {
	UUID         string   // bare UUID, no "uuid:" prefix
	DeviceType   string   // urn:schemas-upnp-org:device:MediaRenderer:1
	ServiceTypes []string // the service types we expose
	LocationURL  string   // http://host:port/description.xml
	Server       string   // SERVER header, e.g. "Linux/1.0 UPnP/1.0 dlna-transcoding-proxy/1.0"
	Interface    string   // optional: bind to this interface's IPv4 addr, e.g. "en0"
	Logger       *slog.Logger
}

// notifyTargets returns every (NT, USN) pair we must announce, per the
// UPnP device architecture spec: the root device, the uuid itself, the
// device type, and each service type.
func (a *Announcer) notifyTargets() [][2]string {
	uuid := "uuid:" + a.UUID
	targets := [][2]string{
		{"upnp:rootdevice", uuid + "::upnp:rootdevice"},
		{uuid, uuid},
		{a.DeviceType, uuid + "::" + a.DeviceType},
	}
	for _, st := range a.ServiceTypes {
		targets = append(targets, [2]string{st, uuid + "::" + st})
	}
	return targets
}

// Run joins the SSDP multicast group, answers M-SEARCH requests, and sends
// periodic NOTIFY ssdp:alive announcements until ctx is cancelled, at which
// point it sends NOTIFY ssdp:byebye and returns.
func (a *Announcer) Run(ctx context.Context) error {
	group, err := net.ResolveUDPAddr("udp4", multicastAddr)
	if err != nil {
		return err
	}

	// Socket for receiving M-SEARCH multicast traffic.
	var ifi *net.Interface
	if a.Interface != "" {
		resolved, _, err := netutil.ResolveInterface(a.Interface)
		if err != nil {
			return fmt.Errorf("resolve SSDP interface: %w", err)
		}
		ifi = resolved
	}
	listenConn, err := net.ListenMulticastUDP("udp4", ifi, group)
	if err != nil {
		return fmt.Errorf("join SSDP multicast group: %w", err)
	}
	defer listenConn.Close()

	// Separate socket for sending unicast replies + multicast NOTIFYs.
	sendConn, err := a.openSendSocket()
	if err != nil {
		return fmt.Errorf("open SSDP send socket: %w", err)
	}
	defer sendConn.Close()

	targets := a.notifyTargets()
	a.Logger.Info("SSDP announcer starting",
		"uuid", a.UUID, "interface", a.Interface,
		"multicast_listen_addr", listenConn.LocalAddr().String(),
		"send_local_addr", sendConn.LocalAddr().String(),
		"notify_target_count", len(targets), "location", a.LocationURL)

	go a.searchResponder(ctx, listenConn)

	a.sendAlive(sendConn, group)
	ticker := time.NewTicker(notifyInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			a.sendByebye(sendConn, group)
			return nil
		case <-ticker.C:
			a.sendAlive(sendConn, group)
		}
	}
}

func (a *Announcer) openSendSocket() (net.PacketConn, error) {
	if a.Interface == "" {
		return net.ListenPacket("udp4", ":0")
	}
	_, ip, err := netutil.ResolveInterface(a.Interface)
	if err != nil {
		return nil, err
	}
	return net.ListenUDP("udp4", &net.UDPAddr{IP: ip, Port: 0})
}

func (a *Announcer) searchResponder(ctx context.Context, listenConn *net.UDPConn) {
	buf := make([]byte, 4096)
	for {
		if ctx.Err() != nil {
			return
		}
		_ = listenConn.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, from, err := listenConn.ReadFromUDP(buf)
		if err != nil {
			continue // timeout is expected; loop and re-check ctx
		}
		msg := string(buf[:n])

		if !strings.HasPrefix(msg, "M-SEARCH") {
			// Anything else on this socket is normal multicast chatter
			// from other UPnP devices (their own NOTIFYs, etc). Logged at
			// Debug so you can distinguish "receiving nothing at all"
			// (interface/firewall problem) from "receiving traffic, just
			// not M-SEARCH requests aimed at us".
			a.Logger.Debug("SSDP multicast traffic received (not M-SEARCH)", "from", from.String(), "bytes", n)
			continue
		}

		st := headerValue(msg, "ST")
		mx := headerValue(msg, "MX")
		a.Logger.Debug("M-SEARCH received", "from", from.String(), "st", st, "mx", mx)

		// Reply from listenConn (bound to :1900), NOT sendConn (ephemeral
		// port). Real DLNA renderers almost universally use a single
		// socket bound to 1900 for both receiving M-SEARCH and sending
		// the unicast reply, and some controllers are strict about the
		// reply's source port matching 1900 as a result. sendConn (pinned
		// to a specific interface) remains reserved for multicast NOTIFY,
		// where interface selection — not source port — is what matters.
		a.respondToSearch(listenConn, from, st)
	}
}

func (a *Announcer) respondToSearch(sendConn net.PacketConn, to *net.UDPAddr, st string) {
	sent := 0
	for _, t := range a.notifyTargets() {
		nt, usn := t[0], t[1]
		if st != "ssdp:all" && st != nt {
			continue
		}
		resp := "HTTP/1.1 200 OK\r\n" +
			"CACHE-CONTROL: max-age=" + fmt.Sprint(maxAge) + "\r\n" +
			"EXT:\r\n" +
			"LOCATION: " + a.LocationURL + "\r\n" +
			"SERVER: " + a.Server + "\r\n" +
			"ST: " + nt + "\r\n" +
			"USN: " + usn + "\r\n\r\n"
		if _, err := sendConn.WriteTo([]byte(resp), to); err != nil {
			a.Logger.Warn("SSDP M-SEARCH reply failed", "to", to.String(), "nt", nt, "err", err)
			continue
		}
		sent++
		a.Logger.Debug("SSDP M-SEARCH reply sent", "to", to.String(), "nt", nt, "usn", usn)
	}
	if sent == 0 {
		a.Logger.Debug("M-SEARCH did not match any of our NT values, no reply sent", "from", to.String(), "st", st)
	} else {
		a.Logger.Info("answered M-SEARCH", "from", to.String(), "st", st, "replies_sent", sent)
	}
}

func (a *Announcer) sendAlive(sendConn net.PacketConn, group *net.UDPAddr) {
	targets := a.notifyTargets()
	sent := 0
	for _, t := range targets {
		nt, usn := t[0], t[1]
		msg := "NOTIFY * HTTP/1.1\r\n" +
			"HOST: " + multicastAddr + "\r\n" +
			"CACHE-CONTROL: max-age=" + fmt.Sprint(maxAge) + "\r\n" +
			"LOCATION: " + a.LocationURL + "\r\n" +
			"SERVER: " + a.Server + "\r\n" +
			"NT: " + nt + "\r\n" +
			"NTS: ssdp:alive\r\n" +
			"USN: " + usn + "\r\n\r\n"
		if _, err := sendConn.WriteTo([]byte(msg), group); err != nil {
			a.Logger.Warn("SSDP NOTIFY alive failed", "nt", nt, "usn", usn, "err", err)
			continue
		}
		sent++
		a.Logger.Debug("sent SSDP NOTIFY ssdp:alive", "nt", nt, "usn", usn)
	}
	a.Logger.Info("SSDP NOTIFY ssdp:alive batch sent", "uuid", a.UUID, "sent", sent, "expected", len(targets))
}

func (a *Announcer) sendByebye(sendConn net.PacketConn, group *net.UDPAddr) {
	targets := a.notifyTargets()
	sent := 0
	for _, t := range targets {
		nt, usn := t[0], t[1]
		msg := "NOTIFY * HTTP/1.1\r\n" +
			"HOST: " + multicastAddr + "\r\n" +
			"NT: " + nt + "\r\n" +
			"NTS: ssdp:byebye\r\n" +
			"USN: " + usn + "\r\n\r\n"
		if _, err := sendConn.WriteTo([]byte(msg), group); err != nil {
			a.Logger.Warn("SSDP NOTIFY byebye failed", "nt", nt, "usn", usn, "err", err)
			continue
		}
		sent++
		a.Logger.Debug("sent SSDP NOTIFY ssdp:byebye", "nt", nt, "usn", usn)
	}
	a.Logger.Info("SSDP NOTIFY ssdp:byebye batch sent", "uuid", a.UUID, "sent", sent, "expected", len(targets))
}

func headerValue(msg, key string) string {
	lines := strings.Split(msg, "\r\n")
	for _, line := range lines {
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(parts[0]), key) {
			return strings.TrimSpace(parts[1])
		}
	}
	return ""
}
