// Package discovery locates the real physical DLNA renderer on the LAN,
// then fetches and parses its UPnP device description so the SOAP relay
// knows where to forward requests.
//
// Three discovery modes (Options.Mode):
//   - "ssdp"   — SSDP M-SEARCH only, matched against Options.TargetIP.
//   - "direct" — skip SSDP entirely, fetch Options.DescriptionURL directly.
//   - "auto"   (default) — try SSDP first, fall back to DescriptionURL if
//     SSDP finds nothing and a DescriptionURL is configured.
//
// Every SSDP response received is logged at Debug level (from address,
// LOCATION, ST, USN), whether or not it matches the target — this is the
// single most useful piece of information when a renderer isn't being
// found: it tells you immediately whether SSDP traffic is arriving at all,
// and from where.
package discovery

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"dlna-transcoding-proxy/internal/netutil"
	"dlna-transcoding-proxy/internal/renderer"
)

const (
	ssdpAddr     = "239.255.255.250:1900"
	searchTarget = "urn:schemas-upnp-org:device:MediaRenderer:1"
)

// Mode selects how Discover locates the real renderer.
type Mode string

const (
	ModeAuto   Mode = "auto"
	ModeSSDP   Mode = "ssdp"
	ModeDirect Mode = "direct"
)

// Options configures a Discover call.
type Options struct {
	TargetIP  string        // required for ssdp/auto modes
	Interface string        // optional: bind to this interface's IPv4 addr, e.g. "en0"
	Timeout   time.Duration // per-attempt SSDP wait, default 4s
	Attempts  int           // SSDP retry count, default 3

	Mode           Mode   // default ModeAuto
	DescriptionURL string // required for direct mode; used as auto's fallback

	Logger *slog.Logger // required for diagnostic output; falls back to slog.Default()
}

func (o Options) withDefaults() Options {
	if o.Timeout <= 0 {
		o.Timeout = 4 * time.Second
	}
	if o.Attempts <= 0 {
		o.Attempts = 3
	}
	if o.Mode == "" {
		o.Mode = ModeAuto
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return o
}

// Discover finds the real renderer per opts.Mode and returns its parsed
// device description.
func Discover(opts Options) (*renderer.Real, error) {
	opts = opts.withDefaults()

	switch opts.Mode {
	case ModeDirect:
		if opts.DescriptionURL == "" {
			return nil, fmt.Errorf("discovery mode %q requires discovery.description_url in config", ModeDirect)
		}
		opts.Logger.Info("fetching renderer description directly (SSDP skipped)", "url", opts.DescriptionURL)
		return fetchAndParse(opts.DescriptionURL)

	case ModeSSDP:
		return ssdpDiscover(opts)

	case ModeAuto:
		real, err := ssdpDiscover(opts)
		if err == nil {
			return real, nil
		}
		if opts.DescriptionURL == "" {
			return nil, fmt.Errorf("%w (and no discovery.description_url configured as a fallback — "+
				"either fix SSDP or set one; see -dump-ssdp to diagnose)", err)
		}
		opts.Logger.Warn("SSDP discovery failed, falling back to direct description_url",
			"err", err, "description_url", opts.DescriptionURL)
		return fetchAndParse(opts.DescriptionURL)

	default:
		return nil, fmt.Errorf("unknown discovery mode %q (expected auto, ssdp, or direct)", opts.Mode)
	}
}

func ssdpDiscover(opts Options) (*renderer.Real, error) {
	var lastErr error
	for attempt := 1; attempt <= opts.Attempts; attempt++ {
		loc, err := searchOnce(opts, attempt)
		if err == nil {
			return fetchAndParse(loc)
		}
		lastErr = err
	}
	return nil, fmt.Errorf("SSDP discovery of %s failed after %d attempts: %w", opts.TargetIP, opts.Attempts, lastErr)
}

func searchOnce(opts Options, attempt int) (string, error) {
	conn, err := bindSocket(opts.Interface)
	if err != nil {
		return "", fmt.Errorf("open UDP socket: %w", err)
	}
	defer conn.Close()

	dst, err := net.ResolveUDPAddr("udp4", ssdpAddr)
	if err != nil {
		return "", err
	}

	req := buildMSearch(searchTarget)
	if _, err := conn.WriteTo([]byte(req), dst); err != nil {
		return "", fmt.Errorf("send M-SEARCH: %w", err)
	}
	opts.Logger.Debug("sent SSDP M-SEARCH",
		"attempt", attempt, "st", searchTarget, "interface", opts.Interface, "local_addr", conn.LocalAddr().String())

	deadline := time.Now().Add(opts.Timeout)
	buf := make([]byte, 8192)
	for {
		if err := conn.SetReadDeadline(deadline); err != nil {
			return "", err
		}
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			return "", fmt.Errorf("no MediaRenderer at %s responded within %s: %w", opts.TargetIP, opts.Timeout, err)
		}

		headers := parseHeaders(buf[:n])
		opts.Logger.Debug("SSDP response received",
			"from", from.String(), "location", headers["LOCATION"], "st", headers["ST"], "usn", headers["USN"])

		udpAddr, ok := from.(*net.UDPAddr)
		if !ok || udpAddr.IP.String() != opts.TargetIP {
			continue // response from some other device on the network
		}
		if headers["LOCATION"] == "" {
			continue
		}
		return headers["LOCATION"], nil
	}
}

// DumpSSDP is a standalone diagnostic: it sends an ssdp:all M-SEARCH and
// logs every response received (from address + LOCATION/ST/USN/SERVER)
// for `duration`, irrespective of source IP, then returns. Use this when
// targeted discovery finds nothing and you need to know whether SSDP
// traffic reaches this host at all, and from which devices.
func DumpSSDP(ifaceName string, duration time.Duration, logger *slog.Logger) error {
	conn, err := bindSocket(ifaceName)
	if err != nil {
		return fmt.Errorf("open UDP socket: %w", err)
	}
	defer conn.Close()

	dst, err := net.ResolveUDPAddr("udp4", ssdpAddr)
	if err != nil {
		return err
	}

	req := buildMSearch("ssdp:all")
	if _, err := conn.WriteTo([]byte(req), dst); err != nil {
		return fmt.Errorf("send M-SEARCH: %w", err)
	}
	logger.Info("dump-ssdp: sent M-SEARCH ssdp:all, listening",
		"interface", ifaceName, "local_addr", conn.LocalAddr().String(), "duration", duration.String())

	deadline := time.Now().Add(duration)
	buf := make([]byte, 8192)
	count := 0
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		if err := conn.SetReadDeadline(deadline); err != nil {
			return err
		}
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			break // deadline reached, not a real error
		}
		count++
		headers := parseHeaders(buf[:n])
		logger.Info("dump-ssdp: response",
			"n", count,
			"from", from.String(),
			"location", headers["LOCATION"],
			"st", headers["ST"],
			"usn", headers["USN"],
			"server", headers["SERVER"],
		)
	}

	logger.Info("dump-ssdp: done", "responses_seen", count)
	if count == 0 {
		logger.Warn("dump-ssdp: zero responses received — check: correct -interface? " +
			"AVR's DLNA/SSDP feature enabled? UDP 1900 blocked by a firewall or client-isolated Wi-Fi? " +
			"host and AVR on the same L2 segment/VLAN?")
	}
	return nil
}

func bindSocket(ifaceName string) (net.PacketConn, error) {
	if ifaceName == "" {
		return net.ListenPacket("udp4", ":0")
	}
	_, ip, err := netutil.ResolveInterface(ifaceName)
	if err != nil {
		return nil, err
	}
	return net.ListenUDP("udp4", &net.UDPAddr{IP: ip, Port: 0})
}

func buildMSearch(st string) string {
	return "M-SEARCH * HTTP/1.1\r\n" +
		"HOST: " + ssdpAddr + "\r\n" +
		"MAN: \"ssdp:discover\"\r\n" +
		"MX: 2\r\n" +
		"ST: " + st + "\r\n\r\n"
}

// parseHeaders parses the header lines of an HTTP-over-UDP SSDP message
// (status line skipped) into an uppercase-keyed map for easy lookup of
// LOCATION/ST/USN/SERVER regardless of the sender's header casing.
func parseHeaders(resp []byte) map[string]string {
	headers := map[string]string{}
	r := bufio.NewReader(bytes.NewReader(resp))
	if _, err := r.ReadString('\n'); err != nil { // skip status line
		return headers
	}
	for {
		line, err := r.ReadString('\n')
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" && err == nil {
			break
		}
		parts := strings.SplitN(trimmed, ":", 2)
		if len(parts) == 2 {
			headers[strings.ToUpper(strings.TrimSpace(parts[0]))] = strings.TrimSpace(parts[1])
		}
		if err != nil {
			break
		}
	}
	return headers
}

func fetchAndParse(locationURL string) (*renderer.Real, error) {
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(locationURL)
	if err != nil {
		return nil, fmt.Errorf("fetch device description %s: %w", locationURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch device description %s: HTTP %d", locationURL, resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read device description body: %w", err)
	}

	return renderer.ParseDescription(body, locationURL)
}
