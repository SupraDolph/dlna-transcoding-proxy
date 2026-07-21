// Command proxy is the DLNA transcoding AVTransport proxy.
//
// Phase 1 scope: for each renderer declared in config, discover the real
// physical renderer via SSDP, expose a virtual MediaRenderer that relays
// every SOAP action to it untouched, and log (without acting on) the codec
// requested by SetAVTransportURI. No FFmpeg, no transcoding yet — this
// phase exists to validate discoverability and full transport control
// (Play/Pause/Stop/Seek/volume) from Symfonium, BubbleUPnP and VLC.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"dlna-transcoding-proxy/internal/config"
	"dlna-transcoding-proxy/internal/device"
	"dlna-transcoding-proxy/internal/discovery"
	"dlna-transcoding-proxy/internal/eventrelay"
	"dlna-transcoding-proxy/internal/logging"
	"dlna-transcoding-proxy/internal/netutil"
	"dlna-transcoding-proxy/internal/playback"
	"dlna-transcoding-proxy/internal/renderer"
	"dlna-transcoding-proxy/internal/soaprelay"
	"dlna-transcoding-proxy/internal/ssdp"
	"dlna-transcoding-proxy/internal/transcoder"
)

const discoveryTimeout = 4 * time.Second

func main() {
	configPath := flag.String("config", "/etc/dlna-transcoding-proxy/config.yaml", "path to YAML config file")
	logLevel := flag.String("log-level", "info", "debug|info|warn|error")
	ifaceFlag := flag.String("interface", "", "network interface to bind SSDP to, e.g. en0 (overrides config network.interface); "+
		"useful on macOS with multiple interfaces")
	dumpSSDP := flag.Bool("dump-ssdp", false, "diagnostic mode: send an ssdp:all M-SEARCH, log every response seen, then exit "+
		"(ignores -config; use -interface to target a specific NIC)")
	dumpDuration := flag.Duration("dump-duration", 10*time.Second, "how long -dump-ssdp listens before exiting")
	flag.Parse()

	logger := logging.New(*logLevel)

	if *dumpSSDP {
		if err := discovery.DumpSSDP(*ifaceFlag, *dumpDuration, logger); err != nil {
			logger.Error("dump-ssdp failed", "err", err)
			os.Exit(1)
		}
		return
	}

	if err := run(*configPath, *ifaceFlag, logger); err != nil {
		logger.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(configPath, ifaceOverride string, logger *slog.Logger) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	iface := cfg.Network.Interface
	if ifaceOverride != "" {
		iface = ifaceOverride
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	mux := http.NewServeMux()
	var announcers []*ssdp.Announcer

	for _, rc := range cfg.Renderers {
		rlog := logger.With("renderer", rc.Name)

		rlog.Info("discovering real renderer", "target_ip", rc.TargetIP, "mode", rc.DiscoveryMode, "interface", iface)
		real, err := discovery.Discover(discovery.Options{
			TargetIP:       rc.TargetIP,
			Interface:      iface,
			Timeout:        discoveryTimeout,
			Mode:           discovery.Mode(rc.DiscoveryMode),
			DescriptionURL: rc.DescriptionURL,
			Logger:         rlog,
		})
		if err != nil {
			return fmt.Errorf("renderer %s: %w", rc.Name, err)
		}
		rlog.Info("discovered real renderer", "friendly_name", real.FriendlyName, "udn", real.UDN)

		ourIP, err := detectLocalIP(rc.TargetIP, iface)
		if err != nil {
			return fmt.Errorf("renderer %s: detect local IP: %w", rc.Name, err)
		}
		ourBaseURL := fmt.Sprintf("http://%s:%d", ourIP, cfg.Listen.HTTPPort)

		uuid := rc.UUID
		if uuid == "" || uuid == "auto" {
			uuid = device.DeriveUUID(rc.Name)
		}
		friendlyName := rc.Name + " (Transcoding)"

		vd := device.NewVirtualDevice(uuid, friendlyName, real)
		loadCtx, loadCancel := context.WithTimeout(ctx, 10*time.Second)
		err = vd.LoadSCPDs(loadCtx)
		loadCancel()
		if err != nil {
			return fmt.Errorf("renderer %s: load SCPDs: %w", rc.Name, err)
		}

		eventRelays := registerRoutes(mux, rc.Name, vd, real, ourBaseURL, rlog, rc.Audio)
		for _, er := range eventRelays {
			go er.Start(ctx)
		}

		announcers = append(announcers, &ssdp.Announcer{
			UUID:         uuid,
			DeviceType:   "urn:schemas-upnp-org:device:MediaRenderer:1",
			ServiceTypes: activeServiceTypes(real),
			LocationURL:  ourBaseURL + "/" + rc.Name + "/description.xml",
			Server:       "Linux/1.0 UPnP/1.0 dlna-transcoding-proxy/1.0",
			Interface:    iface,
			Logger:       rlog,
		})

		rlog.Info("renderer ready", "advertised_as", friendlyName, "uuid", uuid, "location", ourBaseURL+"/"+rc.Name+"/description.xml")
	}

	var wg sync.WaitGroup
	for _, a := range announcers {
		wg.Add(1)
		go func(a *ssdp.Announcer) {
			defer wg.Done()
			if err := a.Run(ctx); err != nil {
				logger.Error("SSDP announcer stopped", "err", err)
			}
		}(a)
	}

	addr := fmt.Sprintf("%s:%d", cfg.Listen.Interface, cfg.Listen.HTTPPort)
	srv := &http.Server{Addr: addr, Handler: mux}

	serveErr := make(chan error, 1)
	go func() {
		logger.Info("HTTP server listening", "addr", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
		close(serveErr)
	}()

	select {
	case <-ctx.Done():
		logger.Info("shutting down")
	case err := <-serveErr:
		if err != nil {
			cancel()
			wg.Wait()
			return fmt.Errorf("HTTP server: %w", err)
		}
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	_ = srv.Shutdown(shutdownCtx)

	wg.Wait() // wait for announcers to send NOTIFY ssdp:byebye
	return nil
}

// registerRoutes wires description.xml, per-service SCPD, control and event
// endpoints for one renderer under the "/<RendererName>/..." path prefix.
func registerRoutes(mux *http.ServeMux, name string, vd *device.VirtualDevice, real *renderer.Real, ourBaseURL string, logger *slog.Logger, policy config.AudioPolicy) []*eventrelay.Relay {
	prefix := "/" + name

	mux.HandleFunc(prefix+"/description.xml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
		_, _ = w.Write(vd.DescriptionXML(ourBaseURL, prefix))
	})

	state := playback.NewState()
	rl := soaprelay.New(real, policy, logger, ourBaseURL+prefix, state)

	mux.HandleFunc(prefix+"/stream", transcoder.Handler(logger, state, transcoder.Policy{MaxSampleRate: policy.MaxSampleRate, MaxBitDepth: policy.MaxBitDepth}))
	var eventRelays []*eventrelay.Relay

	for _, shortName := range device.ServiceShortNames() {
		serviceType, _ := device.ServiceTypeForShortName(shortName)
		if _, ok := real.Service(serviceType); !ok {
			continue // real renderer doesn't expose this optional service
		}

		scpdPath := prefix + "/" + shortName + "/scpd.xml"
		mux.HandleFunc(scpdPath, func(w http.ResponseWriter, r *http.Request) {
			body, ok := vd.SCPD(shortName)
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", `text/xml; charset="utf-8"`)
			_, _ = w.Write(body)
		})

		mux.HandleFunc(prefix+"/"+shortName+"/control", rl.Handler(serviceType))
		svc, _ := real.Service(serviceType)
		er := eventrelay.New(shortName, svc.EventSubURL, ourBaseURL+prefix+"/"+shortName+"/upstream-event", ourBaseURL+prefix, logger)
		mux.HandleFunc(prefix+"/"+shortName+"/event", er.DownstreamHandler)
		mux.HandleFunc(prefix+"/"+shortName+"/upstream-event", er.UpstreamNotifyHandler)
		eventRelays = append(eventRelays, er)
	}
	return eventRelays
}

func activeServiceTypes(real *renderer.Real) []string {
	var types []string
	for _, shortName := range device.ServiceShortNames() {
		st, _ := device.ServiceTypeForShortName(shortName)
		if _, ok := real.Service(st); ok {
			types = append(types, st)
		}
	}
	return types
}

// detectLocalIP finds our own advertised IP. If ifaceName is set, it uses
// that interface's IPv4 address directly. Otherwise it finds which local
// interface address the kernel would use to reach targetIP, without
// actually sending any packets (UDP "connect" just picks a route).
func detectLocalIP(targetIP, ifaceName string) (string, error) {
	if ifaceName != "" {
		_, ip, err := netutil.ResolveInterface(ifaceName)
		if err != nil {
			return "", err
		}
		return ip.String(), nil
	}

	conn, err := net.Dial("udp4", net.JoinHostPort(targetIP, "9"))
	if err != nil {
		return "", err
	}
	defer conn.Close()
	localAddr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		return "", fmt.Errorf("unexpected local address type %T", conn.LocalAddr())
	}
	return localAddr.IP.String(), nil
}
