// Package soaprelay implements the heart of the "AVTransport proxy"
// architecture: every SOAP request a controller (Symfonium, BubbleUPnP,
// VLC...) sends to us is forwarded to the real renderer's control URL, and
// its response is relayed back. The single interception point is
// SetAVTransportURI: when the source codec needs transcoding per the
// renderer's audio policy, <CurrentURI> is rewritten to point at our own
// internal/transcoder streaming endpoint instead of the original URL.
package soaprelay

import (
	"bytes"
	"context"
	"html"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"text/template"
	"time"

	"dlna-transcoding-proxy/internal/playback"
	"dlna-transcoding-proxy/internal/renderer"
	"dlna-transcoding-proxy/internal/transcoder"
)

const soapSetAVTransportURITemplate = `<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
    <s:Body>
        <u:SetAVTransportURI xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">
            <InstanceID>0</InstanceID>
            <CurrentURI>{{.NewURI}}</CurrentURI>
            <CurrentURIMetaData>{{.NewMetaData}}</CurrentURIMetaData>
        </u:SetAVTransportURI>
    </s:Body>
</s:Envelope>`

var setAVTransportURITemplate = template.Must(template.New("soap").Parse(soapSetAVTransportURITemplate))

const soapSetNextAVTransportURITemplate = `<?xml version="1.0" encoding="UTF-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
    <s:Body>
        <u:SetNextAVTransportURI xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">
            <InstanceID>0</InstanceID>
            <NextURI>{{.NewURI}}</NextURI>
            <NextURIMetaData>{{.NewMetaData}}</NextURIMetaData>
        </u:SetNextAVTransportURI>
    </s:Body>
</s:Envelope>`

var setNextAVTransportURITemplate = template.Must(template.New("soap-next").Parse(soapSetNextAVTransportURITemplate))

const maxSOAPBodyBytes = 1 << 20

// CodecPolicy is satisfied by config.AudioPolicy. Kept as an interface so
// soaprelay doesn't need to import the config package's YAML types.
type CodecPolicy interface {
	ActionForCodec(codec string) string      // "direct" or "transcode"
	TargetCodecForCodec(codec string) string // e.g. "wav" — meaningful only when action == "transcode"
}

// Relay forwards SOAP requests for a set of services to the real renderer,
// rewriting SetAVTransportURI when transcoding is required.
type Relay struct {
	Real   *renderer.Real
	Policy CodecPolicy
	Logger *slog.Logger
	Client *http.Client
	State  *playback.State

	// StreamBaseURL is OUR OWN externally-reachable base URL for this
	// renderer, e.g. "http://192.168.0.20:8200/AVR171" — NOT the real
	// renderer's address. Rewritten SetAVTransportURI values point back
	// at StreamBaseURL + "/stream", which internal/transcoder serves.
	// This must be the actual detected LAN address (see cmd/proxy's
	// detectLocalIP) — never hardcode it, since it varies per host/network.
	StreamBaseURL string
}

// New constructs a Relay. streamBaseURL is this renderer's own externally
// reachable base URL, e.g. ourBaseURL+"/"+rendererName (see cmd/proxy).
func New(real *renderer.Real, policy CodecPolicy, logger *slog.Logger, streamBaseURL string, state *playback.State) *Relay {
	return &Relay{
		Real:          real,
		Policy:        policy,
		Logger:        logger,
		StreamBaseURL: streamBaseURL,
		State:         state,
		Client: &http.Client{
			// Deliberately no Transport override here: keep Go's default
			// transport, which reuses persistent (keep-alive) connections.
			// Forcing Connection: close on every relayed request (as an
			// earlier version of this file did) makes the AVR's embedded
			// HTTP server open/close a fresh TCP connection for *every*
			// polled action (GetPositionInfo, GetTransportInfo, ...),
			// which cheap embedded stacks tend to choke on under load —
			// symptoms look like "connection reset by peer" / EOF /
			// "connection refused" shortly after a burst of requests.
			Timeout: 10 * time.Second,
		},
	}
}

// Handler returns an http.HandlerFunc that relays requests for the given
// UPnP serviceType (e.g. renderer.ServiceAVTransport) to the real renderer.
func (rl *Relay) Handler(serviceType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		svc, ok := rl.Real.Service(serviceType)
		if !ok {
			http.Error(w, "service not available on real renderer", http.StatusNotFound)
			return
		}
		rl.relay(w, r, svc)
	}
}

func (rl *Relay) relay(w http.ResponseWriter, r *http.Request, svc renderer.Service) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxSOAPBodyBytes))
	if err != nil {
		http.Error(w, "failed to read request body", http.StatusBadRequest)
		return
	}

	action := ExtractActionName(r.Header.Get("SOAPACTION"))

	if svc.ServiceType == renderer.ServiceAVTransport {
		switch action {
		case "SetAVTransportURI":
			body = rl.interceptSetAVTransportURI(r.Context(), body)
		case "SetNextAVTransportURI":
			body = rl.interceptSetNextAVTransportURI(r.Context(), body)
		case "Pause":
			if rl.State.HasActiveStream() {
				rl.State.Pause()
				rl.Logger.Info("proxy stream paused", "action", action)
				w.WriteHeader(http.StatusOK)
				return
			}
		case "Play":
			if rl.State.IsPaused() {
				rl.State.Play()
				rl.Logger.Info("proxy stream resumed", "action", action)
				w.WriteHeader(http.StatusOK)
				return
			}
		}
	}

	req, err := http.NewRequestWithContext(r.Context(), r.Method, svc.ControlURL, bytes.NewReader(body))
	if err != nil {
		http.Error(w, "failed to build upstream request", http.StatusInternalServerError)
		return
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPACTION", r.Header.Get("SOAPACTION"))
	req.Header.Set("Content-Length", strconv.Itoa(len(body)))
	// NOTE: no Connection/Close override — let http.Client reuse a
	// persistent connection to the real renderer (see comment in New()).

	resp, err := rl.Client.Do(req)
	if err != nil {
		rl.Logger.Error("upstream connection failed", "action", action, "err", err)
		http.Error(w, "upstream renderer error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	for k, vals := range resp.Header {
		w.Header()[k] = vals
	}
	responseBody, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		rl.Logger.Warn("failed to read upstream SOAP response", "action", action, "err", readErr)
	}
	if resp.StatusCode >= http.StatusBadRequest {
		rl.Logger.Warn("upstream SOAP fault", "action", action, "status", resp.StatusCode, "fault", summarizeSOAPFault(responseBody))
	}
	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		if action == "SetVolume" {
			if volume, ok := ExtractDesiredVolume(body); ok {
				rl.State.SetVolume(volume)
			}
		}
		responseBody = rl.applyVirtualState(action, responseBody)
	}
	// The renderer reflects back whatever URI we told it to play — which,
	// for a transcoded track, is OUR /stream proxy URL, not the original
	// source. Controllers correlate "what the renderer reports playing"
	// (GetMediaInfo/GetPositionInfo, and GENA LastChange events) against
	// the original URLs they queued; left unrestored, this mismatch is
	// what causes track/position display to desync after an AVR-driven
	// auto-advance to a queued (SetNextAVTransportURI) track.
	responseBody = RestoreOriginalURIs(rl.StreamBaseURL, responseBody)
	// Rewritten SOAP bodies (virtual volume/transport state) can have a
	// different size from the renderer's original response.
	w.Header().Set("Content-Length", strconv.Itoa(len(responseBody)))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(responseBody)

	rl.Logger.Debug("relayed SOAP action", "action", action, "status", resp.StatusCode)
}

func (rl *Relay) applyVirtualState(action string, body []byte) []byte {
	switch action {
	case "GetVolume":
		if volume, ok := rl.State.Volume(); ok {
			return currentVolumeRe.ReplaceAll(body, []byte("<CurrentVolume>"+strconv.Itoa(volume)+"</CurrentVolume>"))
		}
	case "GetTransportInfo":
		if rl.State.IsPaused() {
			return currentTransportStateRe.ReplaceAll(body, []byte("<CurrentTransportState>PAUSED_PLAYBACK</CurrentTransportState>"))
		}
	}
	return body
}

// interceptSetNextAVTransportURI applies the same rewrite as the current
// track to the controller's queued track. Without it the AVR receives the
// original Opus URI and rejects SetNextAVTransportURI before gapless/queued
// playback can start.
func (rl *Relay) interceptSetNextAVTransportURI(_ context.Context, body []byte) []byte {
	uri, ok := ExtractNextURI(body)
	if !ok {
		rl.Logger.Warn("SetNextAVTransportURI without a parseable NextURI; passing through untouched")
		return body
	}
	codec := GuessCodecFromURI(uri)
	if rl.Policy.ActionForCodec(codec) != "transcode" {
		return body
	}

	target := rl.Policy.TargetCodecForCodec(codec)
	newURI := transcoder.StreamURL(rl.StreamBaseURL, uri, target)
	metadata := rewriteTransportURIMetaData(body, "NextURIMetaData", newURI, transcoder.DLNAProtocolInfo(target))
	var buf bytes.Buffer
	if err := setNextAVTransportURITemplate.Execute(&buf, struct {
		NewURI      string
		NewMetaData string
	}{NewURI: escapeXML(newURI), NewMetaData: escapeXML(metadata)}); err != nil {
		rl.Logger.Error("failed to execute SetNextAVTransportURI template", "err", err)
		return body
	}
	rl.Logger.Info("queued track requires transcoding", "codec", codec, "target", target, "stream_url", newURI)
	return buf.Bytes()
}

// interceptSetAVTransportURI is the ONLY place transcoding logic lives.
// If the source codec needs transcoding per policy, it rewrites
// <CurrentURI> to point at our own /stream endpoint (internal/transcoder)
// instead of the original source; otherwise it passes the body through
// unchanged.
func (rl *Relay) interceptSetAVTransportURI(_ context.Context, body []byte) []byte {
	uri, ok := ExtractCurrentURI(body)
	if !ok {
		rl.Logger.Warn("SetAVTransportURI without a parseable CurrentURI; passing through untouched")
		return body
	}

	codec := GuessCodecFromURI(uri)
	action := rl.Policy.ActionForCodec(codec)

	if action != "transcode" {
		rl.Logger.Debug("SetAVTransportURI: direct play, no transcoding needed", "uri", uri, "codec", codec)
		return body
	}

	target := rl.Policy.TargetCodecForCodec(codec)
	newURI := transcoder.StreamURL(rl.StreamBaseURL, uri, target)
	rl.Logger.Info("transcoding required", "codec", codec, "target", target, "stream_url", newURI)

	var buf bytes.Buffer
	// escapeXML is required: newURI contains "&" (query separators), and
	// unescaped "&" inside XML element content makes the document
	// invalid — most real renderers will reject the SOAP body outright.
	metadata := RewriteCurrentURIMetaData(body, newURI, transcoder.DLNAProtocolInfo(target))
	if err := setAVTransportURITemplate.Execute(&buf, struct {
		NewURI      string
		NewMetaData string
	}{NewURI: escapeXML(newURI), NewMetaData: escapeXML(metadata)}); err != nil {
		rl.Logger.Error("failed to execute SOAP template", "err", err)
		return body
	}
	return buf.Bytes()
}

// streamURLPattern matches our own StreamURL()-generated URLs at whatever
// XML-escaping depth they appear at on the wire: once for a plain SOAP
// response body (GetMediaInfo, GetPositionInfo), twice for a GENA
// LastChange event (whose <Event> document is itself escaped as text
// content of the outer NOTIFY body). The separator capture group tells
// RestoreOriginalURIs which depth it found, so it can re-escape the
// restored original URL to match — inserting it unescaped, or escaped
// once too few/many times, would make the surrounding XML invalid.
func streamURLPattern(streamBaseURL string) *regexp.Regexp {
	prefix := regexp.QuoteMeta(streamBaseURL + "/stream?url=")
	return regexp.MustCompile(prefix + `([^<>&"]*)(&amp;amp;|&amp;|&)format=[A-Za-z0-9]+`)
}

// RestoreOriginalURIs rewrites every occurrence of our own /stream proxy
// URL back to the original source URL it was generated from (recovered
// directly from the url= query parameter — no extra state needed). See
// the call site in relay() and eventrelay's UpstreamNotifyHandler for why:
// controllers need to see the URL they themselves queued, not ours, to
// correctly recognize automatic (gapless/queued) track transitions.
func RestoreOriginalURIs(streamBaseURL string, xmlFragment []byte) []byte {
	if streamBaseURL == "" {
		return xmlFragment
	}
	re := streamURLPattern(streamBaseURL)
	return re.ReplaceAllFunc(xmlFragment, func(match []byte) []byte {
		sub := re.FindSubmatch(match)
		encoded, sep := string(sub[1]), string(sub[2])
		original, err := url.QueryUnescape(encoded)
		if err != nil {
			return match // leave untouched rather than risk corrupting it
		}
		switch sep {
		case "&amp;amp;":
			return []byte(escapeXML(escapeXML(original))) // two levels deep (GENA LastChange)
		case "&amp;":
			return []byte(escapeXML(original)) // one level deep (plain SOAP response)
		default: // bare "&", not normally on the wire but handled defensively
			return []byte(original)
		}
	})
}

func escapeXML(s string) string {
	replacer := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
		"'", "&apos;",
	)
	return replacer.Replace(s)
}

// --- pure helpers (unit-tested, no network) ---------------------------------

var soapActionRe = regexp.MustCompile(`#([A-Za-z0-9_]+)"?$`)

// ExtractActionName pulls the action name out of a SOAPACTION header value,
// e.g. `"urn:schemas-upnp-org:service:AVTransport:1#SetAVTransportURI"`
// -> "SetAVTransportURI".
func ExtractActionName(soapAction string) string {
	m := soapActionRe.FindStringSubmatch(strings.TrimSpace(soapAction))
	if len(m) != 2 {
		return ""
	}
	return m[1]
}

var currentURIRe = regexp.MustCompile(`(?s)<CurrentURI>(.*?)</CurrentURI>`)
var nextURIRe = regexp.MustCompile(`(?s)<NextURI>(.*?)</NextURI>`)
var currentURIMetaDataRe = regexp.MustCompile(`(?s)<CurrentURIMetaData>(.*?)</CurrentURIMetaData>`)
var nextURIMetaDataRe = regexp.MustCompile(`(?s)<NextURIMetaData>(.*?)</NextURIMetaData>`)
var didlProtocolInfoRe = regexp.MustCompile(`(?s)(<res\b[^>]*\bprotocolInfo=")[^"]*(")`)
var didlResValueRe = regexp.MustCompile(`(?s)(<res\b[^>]*>).*?(</res>)`)
var desiredVolumeRe = regexp.MustCompile(`(?s)<DesiredVolume>\s*([0-9]+)\s*</DesiredVolume>`)
var currentVolumeRe = regexp.MustCompile(`(?s)<CurrentVolume>.*?</CurrentVolume>`)
var currentTransportStateRe = regexp.MustCompile(`(?s)<CurrentTransportState>.*?</CurrentTransportState>`)

// ExtractCurrentURI extracts the <CurrentURI> element's text content from a
// SetAVTransportURI SOAP envelope.
func ExtractCurrentURI(soapBody []byte) (string, bool) {
	return extractURI(currentURIRe, soapBody)
}

// ExtractNextURI extracts the <NextURI> value from SetNextAVTransportURI.
func ExtractNextURI(soapBody []byte) (string, bool) {
	return extractURI(nextURIRe, soapBody)
}

func extractURI(re *regexp.Regexp, soapBody []byte) (string, bool) {
	m := re.FindSubmatch(soapBody)
	if len(m) != 2 {
		return "", false
	}
	uri := unescapeXMLEntities(strings.TrimSpace(string(m[1])))
	if uri == "" {
		return "", false
	}
	return uri, true
}

// ExtractDesiredVolume returns the controller's requested UPnP volume.
func ExtractDesiredVolume(soapBody []byte) (int, bool) {
	m := desiredVolumeRe.FindSubmatch(soapBody)
	if len(m) != 2 {
		return 0, false
	}
	volume, err := strconv.Atoi(string(m[1]))
	if err != nil {
		return 0, false
	}
	return volume, true
}

// ExtractCurrentURIMetaData returns the decoded DIDL-Lite carried inside a
// SetAVTransportURI envelope.
func ExtractCurrentURIMetaData(soapBody []byte) string {
	return extractURIMetaData(currentURIMetaDataRe, soapBody)
}

func extractURIMetaData(re *regexp.Regexp, soapBody []byte) string {
	m := re.FindSubmatch(soapBody)
	if len(m) != 2 {
		return ""
	}
	return unescapeXMLEntities(strings.TrimSpace(string(m[1])))
}

// RewriteCurrentURIMetaData preserves the controller's title, artist and
// artwork while updating the resource URL and protocolInfo for our stream.
// AVR171 validates DIDL-Lite during SetAVTransportURI and rejects empty or
// mismatched metadata before it ever requests the media URL.
func RewriteCurrentURIMetaData(soapBody []byte, streamURI, protocolInfo string) string {
	return rewriteTransportURIMetaData(soapBody, "CurrentURIMetaData", streamURI, protocolInfo)
}

func rewriteTransportURIMetaData(soapBody []byte, metadataElement, streamURI, protocolInfo string) string {
	metadata := ExtractCurrentURIMetaData(soapBody)
	if metadataElement == "NextURIMetaData" {
		metadata = extractURIMetaData(nextURIMetaDataRe, soapBody)
	}
	if metadata == "" {
		return `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/"><item id="transcoded" parentID="0" restricted="1"><dc:title>Transcoded audio</dc:title><upnp:class>object.item.audioItem.musicTrack</upnp:class><res protocolInfo="` + protocolInfo + `">` + html.EscapeString(streamURI) + `</res></item></DIDL-Lite>`
	}
	metadata = didlProtocolInfoRe.ReplaceAllString(metadata, `${1}`+protocolInfo+`${2}`)
	return didlResValueRe.ReplaceAllString(metadata, `${1}`+html.EscapeString(streamURI)+`${2}`)
}

var upnpErrorCodeRe = regexp.MustCompile(`(?s)<errorCode>\s*([^<]+)\s*</errorCode>`)
var upnpErrorDescriptionRe = regexp.MustCompile(`(?s)<errorDescription>\s*([^<]+)\s*</errorDescription>`)

func summarizeSOAPFault(body []byte) string {
	code := "unknown"
	if m := upnpErrorCodeRe.FindSubmatch(body); len(m) == 2 {
		code = strings.TrimSpace(string(m[1]))
	}
	description := ""
	if m := upnpErrorDescriptionRe.FindSubmatch(body); len(m) == 2 {
		description = strings.TrimSpace(string(m[1]))
	}
	if description == "" {
		return "UPnP error " + code
	}
	return "UPnP error " + code + ": " + description
}

// GuessCodecFromURI makes a best-effort codec guess from a URL's path
// extension. Normalized to match the YAML configuration keys.
func GuessCodecFromURI(rawURI string) string {
	clean := rawURI
	if i := strings.IndexAny(clean, "?#"); i != -1 {
		clean = clean[:i]
	}
	ext := strings.ToLower(strings.TrimPrefix(path.Ext(clean), "."))
	switch ext {
	case "opus", "ogg", "oga":
		return "opus"
	case "flac":
		return "flac"
	case "mp3":
		return "mp3"
	case "aac", "m4a":
		return "aac"
	case "wav":
		return "pcm"
	case "alac":
		return "alac"
	case "":
		return "unknown"
	default:
		return ext
	}
}

func unescapeXMLEntities(s string) string {
	replacer := strings.NewReplacer(
		"&amp;", "&",
		"&lt;", "<",
		"&gt;", ">",
		"&quot;", `"`,
		"&apos;", "'",
	)
	return replacer.Replace(s)
}
