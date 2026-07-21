// Package device builds the virtual renderer's own UPnP device description
// (the XML a controller like Symfonium fetches after SSDP discovery) and
// serves the SCPD (service description) documents needed for each service.
//
// Phase 1 scope: we advertise exactly the same three services as the real
// renderer (AVTransport, RenderingControl, ConnectionManager) and serve the
// real renderer's own SCPD documents byte-for-byte, since in relay mode we
// support exactly the actions the real device supports. Only the URLs
// change — they now point back to us instead of the physical AVR.
package device

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"dlna-transcoding-proxy/internal/renderer"
)

// Paths we expose under our own HTTP server for a given service. Kept
// simple and predictable: /<ServiceShortName>/{control,event,scpd.xml}.
const (
	pathControl = "control"
	pathEvent   = "event"
	pathSCPD    = "scpd.xml"
)

// serviceMeta pairs a UPnP serviceType with the short path segment and
// serviceId we advertise for it.
var serviceMeta = []struct {
	Type      string
	ShortName string
	ServiceID string
}{
	{renderer.ServiceAVTransport, "AVTransport", "urn:upnp-org:serviceId:AVTransport"},
	{renderer.ServiceRenderingControl, "RenderingControl", "urn:upnp-org:serviceId:RenderingControl"},
	{renderer.ServiceConnectionManager, "ConnectionManager", "urn:upnp-org:serviceId:ConnectionManager"},
}

// VirtualDevice is our own MediaRenderer, sitting in front of Real.
type VirtualDevice struct {
	UUID         string
	FriendlyName string
	Real         *renderer.Real

	scpdCache map[string][]byte // keyed by ShortName
}

// NewVirtualDevice constructs a VirtualDevice for the given real renderer.
func NewVirtualDevice(uuid, friendlyName string, real *renderer.Real) *VirtualDevice {
	return &VirtualDevice{
		UUID:         uuid,
		FriendlyName: friendlyName,
		Real:         real,
		scpdCache:    map[string][]byte{},
	}
}

// LoadSCPDs fetches and caches the real renderer's SCPD document for every
// service we advertise. Called once at startup — we are stateless, this is
// just an in-memory cache, never written to disk.
func (v *VirtualDevice) LoadSCPDs(ctx context.Context) error {
	client := &http.Client{Timeout: 5 * time.Second}
	for _, sm := range serviceMeta {
		svc, ok := v.Real.Service(sm.Type)
		if !ok {
			continue // real device doesn't expose this optional service
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, svc.SCPDURL, nil)
		if err != nil {
			return fmt.Errorf("build SCPD request for %s: %w", sm.ShortName, err)
		}
		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("fetch SCPD for %s: %w", sm.ShortName, err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return fmt.Errorf("read SCPD for %s: %w", sm.ShortName, err)
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("fetch SCPD for %s: HTTP %d", sm.ShortName, resp.StatusCode)
		}
		v.scpdCache[sm.ShortName] = body
	}
	return nil
}

// SCPD returns the cached SCPD document for a service short name
// ("AVTransport", "RenderingControl", "ConnectionManager").
func (v *VirtualDevice) SCPD(shortName string) ([]byte, bool) {
	b, ok := v.scpdCache[shortName]
	return b, ok
}

// DescriptionXML renders our root device description, with every service
// URL pointing at ourBaseURL (e.g. "http://192.168.0.50:8200") instead of
// the physical AVR.
func (v *VirtualDevice) DescriptionXML(ourBaseURL string, prefix string) []byte {
    services := ""
    for _, sm := range serviceMeta {
        if _, ok := v.Real.Service(sm.Type); !ok {
            continue
        }
        
        // CORRECTION : On injecte le 'prefix' (qui contient par exemple "/AVR171")
        // au début de chaque URL de service.
        services += fmt.Sprintf(`
      <service>
        <serviceType>%s</serviceType>
        <serviceId>%s</serviceId>
        <SCPDURL>%s/%s/%s</SCPDURL>
        <controlURL>%s/%s/%s</controlURL>
        <eventSubURL>%s/%s/%s</eventSubURL>
      </service>`, 
            sm.Type, 
            sm.ServiceID, 
            prefix, sm.ShortName, pathSCPD,
            prefix, sm.ShortName, pathControl,
            prefix, sm.ShortName, pathEvent)
    }

    xml := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<root xmlns="urn:schemas-upnp-org:device-1-0">
  <specVersion>
    <major>1</major>
    <minor>0</minor>
  </specVersion>
  <URLBase>%s</URLBase>
  <device>
    <deviceType>urn:schemas-upnp-org:device:MediaRenderer:1</deviceType>
    <friendlyName>%s</friendlyName>
    <manufacturer>dlna-transcoding-proxy</manufacturer>
    <manufacturerURL>https://github.com/</manufacturerURL>
    <modelName>Transcoding Proxy for %s</modelName>
    <modelDescription>Virtual DLNA renderer relaying to %s, transcoding unsupported codecs on the fly</modelDescription>
    <UDN>uuid:%s</UDN>
    <serviceList>%s
    </serviceList>
  </device>
</root>`, ourBaseURL, v.FriendlyName, v.Real.FriendlyName, v.Real.FriendlyName, v.UUID, services)

    return []byte(xml)
}

// ServiceShortNames exposes the list of short names we advertise, for
// route registration in the HTTP server.
func ServiceShortNames() []string {
	names := make([]string, 0, len(serviceMeta))
	for _, sm := range serviceMeta {
		names = append(names, sm.ShortName)
	}
	return names
}

// ServiceTypeForShortName maps back from short name to full UPnP serviceType.
func ServiceTypeForShortName(shortName string) (string, bool) {
	for _, sm := range serviceMeta {
		if sm.ShortName == shortName {
			return sm.Type, true
		}
	}
	return "", false
}
