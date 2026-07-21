package soaprelay

import (
	"strings"
	"testing"
)

func TestExtractActionName(t *testing.T) {
	cases := map[string]string{
		`"urn:schemas-upnp-org:service:AVTransport:1#SetAVTransportURI"`: "SetAVTransportURI",
		`"urn:schemas-upnp-org:service:AVTransport:1#Play"`:              "Play",
		`urn:schemas-upnp-org:service:RenderingControl:1#SetVolume`:      "SetVolume",
		``:        "",
		`garbage`: "",
	}
	for in, want := range cases {
		if got := ExtractActionName(in); got != want {
			t.Errorf("ExtractActionName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestExtractCurrentURI(t *testing.T) {
	body := []byte(`<?xml version="1.0"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/">
  <s:Body>
    <u:SetAVTransportURI xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">
      <InstanceID>0</InstanceID>
      <CurrentURI>http://jellyfin.local:8096/Audio/123/stream.opus?static=true&amp;foo=bar</CurrentURI>
      <CurrentURIMetaData></CurrentURIMetaData>
    </u:SetAVTransportURI>
  </s:Body>
</s:Envelope>`)

	uri, ok := ExtractCurrentURI(body)
	if !ok {
		t.Fatal("expected CurrentURI to be found")
	}
	want := "http://jellyfin.local:8096/Audio/123/stream.opus?static=true&foo=bar"
	if uri != want {
		t.Errorf("ExtractCurrentURI() = %q, want %q", uri, want)
	}
}

func TestExtractCurrentURI_Missing(t *testing.T) {
	_, ok := ExtractCurrentURI([]byte(`<s:Envelope><s:Body><u:Play/></s:Body></s:Envelope>`))
	if ok {
		t.Fatal("expected no CurrentURI to be found")
	}
}

func TestExtractNextURI(t *testing.T) {
	uri, ok := ExtractNextURI([]byte(`<NextURI>http://jellyfin.local/track.opus?x=1&amp;y=2</NextURI>`))
	if !ok || uri != "http://jellyfin.local/track.opus?x=1&y=2" {
		t.Fatalf("ExtractNextURI() = %q, %v", uri, ok)
	}
}

func TestGuessCodecFromURI(t *testing.T) {
	cases := map[string]string{
		"http://host/stream.opus?x=1": "opus",
		"http://host/track.flac":      "flac",
		"http://host/song.mp3":        "mp3",
		"http://host/song.m4a":        "aac",
		"http://host/noext":           "unknown",
	}
	for in, want := range cases {
		if got := GuessCodecFromURI(in); got != want {
			t.Errorf("GuessCodecFromURI(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRewriteCurrentURIMetaData(t *testing.T) {
	body := []byte(`<CurrentURIMetaData>&lt;DIDL-Lite&gt;&lt;item&gt;&lt;dc:title&gt;Track&lt;/dc:title&gt;&lt;res protocolInfo="http-get:*:audio/ogg:*"&gt;https://example.test/track.opus&lt;/res&gt;&lt;/item&gt;&lt;/DIDL-Lite&gt;</CurrentURIMetaData>`)
	got := RewriteCurrentURIMetaData(body, "http://proxy.test/stream?format=lpcm&x=1", "http-get:*:audio/L16;rate=48000;channels=2:DLNA.ORG_PN=LPCM")
	for _, want := range []string{
		"<dc:title>Track</dc:title>",
		`protocolInfo="http-get:*:audio/L16;rate=48000;channels=2:DLNA.ORG_PN=LPCM"`,
		"http://proxy.test/stream?format=lpcm&amp;x=1",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("rewritten DIDL-Lite missing %q: %s", want, got)
		}
	}
}

func TestSummarizeSOAPFault(t *testing.T) {
	got := summarizeSOAPFault([]byte(`<UPnPError><errorCode>701</errorCode><errorDescription>Transition not available</errorDescription></UPnPError>`))
	if got != "UPnP error 701: Transition not available" {
		t.Errorf("summarizeSOAPFault() = %q", got)
	}
}

func TestExtractDesiredVolume(t *testing.T) {
	volume, ok := ExtractDesiredVolume([]byte(`<DesiredVolume>37</DesiredVolume>`))
	if !ok || volume != 37 {
		t.Fatalf("ExtractDesiredVolume() = %d, %v", volume, ok)
	}
}
