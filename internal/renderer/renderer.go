// Package renderer models the *real* physical DLNA renderer (e.g. the
// Harman Kardon AVR) that we sit in front of. It holds everything the
// SOAP relay needs to forward requests untouched: each service's control
// URL, event subscription URL and SCPD URL, already resolved to absolute
// URLs.
package renderer

import (
	"encoding/xml"
	"fmt"
	"net/url"
)

// Well-known UPnP AV service types we care about. Anything else described
// by the real device is ignored — we only proxy MediaRenderer services.
const (
	ServiceAVTransport       = "urn:schemas-upnp-org:service:AVTransport:1"
	ServiceRenderingControl  = "urn:schemas-upnp-org:service:RenderingControl:1"
	ServiceConnectionManager = "urn:schemas-upnp-org:service:ConnectionManager:1"
)

// Service is one UPnP service exposed by the real renderer, with URLs
// already resolved to absolute form.
type Service struct {
	ServiceType string
	ServiceID   string
	SCPDURL     string
	ControlURL  string
	EventSubURL string
}

// Real represents the physical renderer discovered on the network.
type Real struct {
	UDN          string // e.g. "uuid:abcd-..."
	FriendlyName string
	BaseURL      string // scheme://host:port, derived from the description.xml location
	Services     map[string]Service
}

// Service looks up a service by its UPnP serviceType, e.g. ServiceAVTransport.
func (r *Real) Service(serviceType string) (Service, bool) {
	s, ok := r.Services[serviceType]
	return s, ok
}

// --- XML description parsing -------------------------------------------------

type descriptionXML struct {
	XMLName xml.Name `xml:"root"`
	URLBase string   `xml:"URLBase"`
	Device  struct {
		DeviceType   string `xml:"deviceType"`
		FriendlyName string `xml:"friendlyName"`
		UDN          string `xml:"UDN"`
		ServiceList  struct {
			Service []struct {
				ServiceType string `xml:"serviceType"`
				ServiceID   string `xml:"serviceId"`
				SCPDURL     string `xml:"SCPDURL"`
				ControlURL  string `xml:"controlURL"`
				EventSubURL string `xml:"eventSubURL"`
			} `xml:"service"`
		} `xml:"serviceList"`
	} `xml:"device"`
}

// ParseDescription parses a UPnP device description.xml document fetched
// from locationURL and resolves every service URL to an absolute URL.
func ParseDescription(body []byte, locationURL string) (*Real, error) {
	var doc descriptionXML
	if err := xml.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("parse device description: %w", err)
	}

	loc, err := url.Parse(locationURL)
	if err != nil {
		return nil, fmt.Errorf("parse location URL: %w", err)
	}

	base := loc
	if doc.URLBase != "" {
		if b, err := url.Parse(doc.URLBase); err == nil {
			base = b
		}
	}

	r := &Real{
		UDN:          doc.Device.UDN,
		FriendlyName: doc.Device.FriendlyName,
		BaseURL:      base.Scheme + "://" + base.Host,
		Services:     map[string]Service{},
	}

	for _, s := range doc.Device.ServiceList.Service {
		r.Services[s.ServiceType] = Service{
			ServiceType: s.ServiceType,
			ServiceID:   s.ServiceID,
			SCPDURL:     resolve(base, s.SCPDURL),
			ControlURL:  resolve(base, s.ControlURL),
			EventSubURL: resolve(base, s.EventSubURL),
		}
	}

	if r.UDN == "" {
		return nil, fmt.Errorf("device description has no UDN")
	}
	if _, ok := r.Services[ServiceAVTransport]; !ok {
		return nil, fmt.Errorf("device %s does not expose AVTransport — not a MediaRenderer", r.FriendlyName)
	}

	return r, nil
}

func resolve(base *url.URL, ref string) string {
	if ref == "" {
		return ""
	}
	refURL, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	return base.ResolveReference(refURL).String()
}
