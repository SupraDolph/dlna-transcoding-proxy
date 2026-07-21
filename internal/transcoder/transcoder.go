// Package transcoder implements the actual FFmpeg-backed streaming
// endpoint that a rewritten SetAVTransportURI points the real renderer at.
//
// Flow: internal/soaprelay rewrites <CurrentURI> from the original source
// (e.g. an Opus stream from Jellyfin) to
// "http://<us>/<Renderer>/stream?url=<original, url-encoded>&format=wav".
// The real renderer then issues a normal HTTP GET against that URL — same
// as it would against any direct media URL — and this package is what
// answers that GET: it spawns `ffmpeg -i <original> ... pipe:1` and streams
// stdout directly into the HTTP response body as it's produced. Nothing is
// buffered to disk; nothing is cached; if the renderer disconnects mid
// stream, the request context is cancelled and the ffmpeg process is
// killed with it.
package transcoder

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os/exec"

	"dlna-transcoding-proxy/internal/playback"
)

// outputFormat describes how to invoke ffmpeg and what to tell the
// renderer the response Content-Type is, for one target format.
type outputFormat struct {
	contentType string
	ffmpegArgs  func(sampleRate, bitDepth int) []string
}

// Policy caps the output generated for one renderer.
type Policy struct{ MaxSampleRate, MaxBitDepth int }

var formats = map[string]outputFormat{
	// The AVR171 advertises DLNA LPCM (audio/L16), not audio/wav.  This is
	// raw, big-endian 16-bit PCM — deliberately not a WAV container.
	"lpcm": {
		contentType: "audio/L16;rate=48000;channels=2",
		ffmpegArgs: func(sampleRate, bitDepth int) []string {
			return []string{"-acodec", "pcm_s16be", "-ar", fmt.Sprint(sampleRate), "-ac", "2", "-f", "s16be"}
		},
	},
	"wav": {
		contentType: "audio/wav",
		ffmpegArgs: func(sampleRate, bitDepth int) []string {
			codec := "pcm_s16le"
			if bitDepth >= 24 {
				codec = "pcm_s24le"
			}
			return []string{"-acodec", codec, "-ar", fmt.Sprint(sampleRate), "-ac", "2", "-f", "wav"}
		},
	},
	"flac": {
		contentType: "audio/flac",
		ffmpegArgs: func(sampleRate, bitDepth int) []string {
			return []string{"-acodec", "flac", "-ar", fmt.Sprint(sampleRate), "-ac", "2", "-f", "flac"}
		},
	},
	"mp3": {
		contentType: "audio/mpeg",
		ffmpegArgs: func(sampleRate, bitDepth int) []string {
			return []string{"-acodec", "libmp3lame", "-b:a", "256k", "-ar", fmt.Sprint(sampleRate), "-ac", "2", "-f", "mp3"}
		},
	},
}

var dlnaProtocolInfo = map[string]string{
	"lpcm": "http-get:*:audio/L16;rate=48000;channels=2:DLNA.ORG_PN=LPCM",
	"wav":  "http-get:*:audio/wav:*",
	"flac": "http-get:*:audio/flac:*",
	"mp3":  "http-get:*:audio/mpeg:DLNA.ORG_PN=MP3",
}

const (
	defaultSampleRate = 48000
	defaultBitDepth   = 16
)

// Handler returns an http.HandlerFunc serving GET /<Renderer>/stream.
// Query params:
//
//	url    - required, the original (source) media URL, url-encoded.
//	format - optional, one of "lpcm" (default), "wav", "flac", "mp3".
func Handler(logger *slog.Logger, state *playback.State, policy Policy) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		source := r.URL.Query().Get("url")
		if source == "" {
			http.Error(w, "missing required query parameter: url", http.StatusBadRequest)
			return
		}

		formatName := r.URL.Query().Get("format")
		if formatName == "" {
			formatName = "lpcm"
		}
		format, ok := formats[formatName]
		if !ok {
			http.Error(w, fmt.Sprintf("unsupported target format %q", formatName), http.StatusBadRequest)
			return
		}

		rlog := logger.With("source", source, "format", formatName, "renderer_addr", r.RemoteAddr)
		rlog.Info("transcode stream requested")
		endStream := state.BeginStream()
		defer endStream()

		args := []string{"-nostdin", "-loglevel", "warning", "-i", source, "-vn"}
		sampleRate, bitDepth := normalizePolicy(policy)
		args = append(args, format.ffmpegArgs(sampleRate, bitDepth)...)
		args = append(args, "pipe:1")

		cmd := exec.CommandContext(r.Context(), "ffmpeg", args...)
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			rlog.Error("failed to open ffmpeg stdout pipe", "err", err)
			http.Error(w, "transcoder error", http.StatusBadGateway)
			return
		}
		stderr, err := cmd.StderrPipe()
		if err != nil {
			rlog.Error("failed to open ffmpeg stderr pipe", "err", err)
			http.Error(w, "transcoder error", http.StatusBadGateway)
			return
		}

		if err := cmd.Start(); err != nil {
			rlog.Error("failed to start ffmpeg (is it installed and on PATH?)", "err", err)
			http.Error(w, "transcoder unavailable", http.StatusBadGateway)
			return
		}

		// Log ffmpeg's stderr (warnings/errors only, per -loglevel above)
		// line by line for diagnosability, without blocking the stream.
		go func() {
			s := bufio.NewScanner(stderr)
			for s.Scan() {
				rlog.Warn("ffmpeg", "line", s.Text())
			}
		}()

		// Content-Length is unknown ahead of time (we're transcoding
		// live) — deliberately not set, so net/http switches to chunked
		// transfer encoding. Most DLNA renderers handle this fine for
		// streamed audio; a renderer that hard-requires Content-Length
		// would need a different approach (e.g. pre-transcode to a temp
		// file), which is out of scope for this endpoint.
		w.Header().Set("Content-Type", format.contentType)
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)

		if r.Method == http.MethodHead {
			_ = cmd.Process.Kill()
			return
		}

		flusher, canFlush := w.(http.Flusher)
		written, copyErr := copyAndFlush(r.Context(), w, stdout, flusher, canFlush, state)

		waitErr := cmd.Wait()
		rlog.Info("transcode stream ended", "bytes_written", written, "copy_err", errString(copyErr), "ffmpeg_err", errString(waitErr))
	}
}

func normalizePolicy(policy Policy) (int, int) {
	rate, depth := policy.MaxSampleRate, policy.MaxBitDepth
	if rate <= 0 {
		rate = defaultSampleRate
	}
	if depth <= 0 {
		depth = defaultBitDepth
	}
	return rate, depth
}

// DLNAProtocolInfo returns the DIDL-Lite protocolInfo matching a stream
// format. The SOAP relay uses it when it rewrites media metadata.
func DLNAProtocolInfo(format string) string {
	if protocolInfo, ok := dlnaProtocolInfo[format]; ok {
		return protocolInfo
	}
	return dlnaProtocolInfo["lpcm"]
}

// copyAndFlush copies src to dst, flushing after every chunk when dst
// supports it, so the renderer starts receiving audio immediately instead
// of waiting for an internal buffer to fill.
func copyAndFlush(ctx context.Context, dst io.Writer, src io.Reader, flusher http.Flusher, canFlush bool, state *playback.State) (int64, error) {
	buf := make([]byte, 32*1024)
	var total int64
	for {
		if err := state.WaitUntilPlaying(ctx); err != nil {
			return total, err
		}
		n, readErr := src.Read(buf)
		if n > 0 {
			if _, writeErr := dst.Write(buf[:n]); writeErr != nil {
				return total, writeErr
			}
			total += int64(n)
			if canFlush {
				flusher.Flush()
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				return total, nil
			}
			return total, readErr
		}
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// StreamURL builds the URL that SetAVTransportURI should be rewritten to
// point at, given our own externally-reachable base URL for this renderer
// (e.g. "http://192.168.100.177:8200/AVR171"), the original source URL,
// and the target format.
func StreamURL(rendererBaseURL, sourceURL, format string) string {
	return rendererBaseURL + "/stream?url=" + url.QueryEscape(sourceURL) + "&format=" + url.QueryEscape(format)
}
