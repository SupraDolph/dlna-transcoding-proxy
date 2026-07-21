// Package config loads the proxy's YAML configuration.
//
// NOTE ON THE PARSER: this is intentionally NOT a general-purpose YAML
// parser. It understands exactly the subset of YAML needed for the schema
// documented in config/config.example.yaml (2-space indentation, string
// scalars, no flow style, no anchors/multiline strings). This keeps the
// project dependency-free (no gopkg.in/yaml.v3, no network needed to build).
//
// If the config format grows beyond this subset, swap this file's parser
// for gopkg.in/yaml.v3 and keep the Config/RendererConfig types unchanged.
package config

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// AudioRule describes how a given codec should be handled for a renderer.
type AudioRule struct {
	Action string // "direct" or "transcode"
	Codec  string // target codec when Action == "transcode", e.g. "wav"
}

// AudioPolicy is the per-renderer audio compatibility matrix.
type AudioPolicy struct {
	Rules         map[string]AudioRule // keyed by source codec, e.g. "opus"
	MaxSampleRate int
	MaxBitDepth   int
}

// RendererConfig describes one physical DLNA renderer we sit in front of.
type RendererConfig struct {
	Name       string // config key, e.g. "AVR171"
	UUID       string // "auto" generates a stable UUID derived from Name
	TargetIP   string
	TargetPort int // 0 = discover via SSDP by matching TargetIP

	DiscoveryMode  string // "auto" (default), "ssdp", or "direct" — see internal/discovery
	DescriptionURL string // required for "direct" mode; used as "auto"'s SSDP fallback

	Audio AudioPolicy
}

// NetworkConfig controls which local network interface SSDP traffic binds
// to. Optional — leave interface empty to let the OS pick. Useful on
// multi-homed hosts (macOS with Wi-Fi + Ethernet + VPN utun interfaces)
// where the default route often isn't the LAN the renderer is on.
type NetworkConfig struct {
	Interface string
}

// ListenConfig controls how our own HTTP+SSDP endpoints bind.
type ListenConfig struct {
	Interface string // bind address, "" = all interfaces
	HTTPPort  int    // default 8200
}

// Config is the root configuration object.
type Config struct {
	Listen    ListenConfig
	Network   NetworkConfig
	Renderers []RendererConfig
}

// Load reads and parses a YAML config file at path.
func Load(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open config: %w", err)
	}
	defer f.Close()

	root, err := parseIndented(f)
	if err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	cfg := &Config{
		Listen: ListenConfig{HTTPPort: 8200},
	}

	if listen, ok := root["listen"].(map[string]any); ok {
		if v, ok := listen["interface"].(string); ok {
			cfg.Listen.Interface = v
		}
		if v, ok := listen["http_port"].(string); ok {
			port, err := strconv.Atoi(v)
			if err != nil {
				return nil, fmt.Errorf("listen.http_port: %w", err)
			}
			cfg.Listen.HTTPPort = port
		}
	}

	if network, ok := root["network"].(map[string]any); ok {
		if v, ok := network["interface"].(string); ok {
			cfg.Network.Interface = v
		}
	}

	renderersNode, ok := root["renderers"].(map[string]any)
	if !ok || len(renderersNode) == 0 {
		return nil, fmt.Errorf("config must declare at least one renderer under 'renderers:'")
	}

	for name, raw := range renderersNode {
		node, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("renderers.%s: expected a mapping", name)
		}
		rc, err := parseRenderer(name, node)
		if err != nil {
			return nil, err
		}
		cfg.Renderers = append(cfg.Renderers, rc)
	}

	return cfg, nil
}

func parseRenderer(name string, node map[string]any) (RendererConfig, error) {
	rc := RendererConfig{
		Name:          name,
		UUID:          "auto",
		DiscoveryMode: "auto",
		Audio: AudioPolicy{
			Rules:         map[string]AudioRule{},
			MaxSampleRate: 48000,
			MaxBitDepth:   16,
		},
	}

	if v, ok := node["uuid"].(string); ok && v != "" {
		rc.UUID = v
	}

	if disc, ok := node["discovery"].(map[string]any); ok {
		if v, ok := disc["mode"].(string); ok && v != "" {
			rc.DiscoveryMode = v
		}
		if v, ok := disc["description_url"].(string); ok {
			rc.DescriptionURL = v
		}
	}

	target, ok := node["target"].(map[string]any)
	if !ok {
		return rc, fmt.Errorf("renderers.%s.target is required", name)
	}
	ip, ok := target["ip"].(string)
	if !ok || ip == "" {
		return rc, fmt.Errorf("renderers.%s.target.ip is required", name)
	}
	rc.TargetIP = ip
	if v, ok := target["port"].(string); ok && v != "" {
		port, err := strconv.Atoi(v)
		if err != nil {
			return rc, fmt.Errorf("renderers.%s.target.port: %w", name, err)
		}
		rc.TargetPort = port
	}

	if audio, ok := node["audio"].(map[string]any); ok {
		for key, raw := range audio {
			switch key {
			case "max_samplerate":
				if v, ok := raw.(string); ok {
					n, err := strconv.Atoi(v)
					if err != nil {
						return rc, fmt.Errorf("renderers.%s.audio.max_samplerate: %w", name, err)
					}
					rc.Audio.MaxSampleRate = n
				}
			case "max_bitdepth":
				if v, ok := raw.(string); ok {
					n, err := strconv.Atoi(v)
					if err != nil {
						return rc, fmt.Errorf("renderers.%s.audio.max_bitdepth: %w", name, err)
					}
					rc.Audio.MaxBitDepth = n
				}
			default:
				ruleNode, ok := raw.(map[string]any)
				if !ok {
					return rc, fmt.Errorf("renderers.%s.audio.%s: expected a mapping", name, key)
				}
				rule := AudioRule{Action: "direct"}
				if v, ok := ruleNode["action"].(string); ok {
					rule.Action = v
				}
				if v, ok := ruleNode["codec"].(string); ok {
					rule.Codec = v
				}
				rc.Audio.Rules[strings.ToLower(key)] = rule
			}
		}
	}

	return rc, nil
}

// parseIndented turns 2-space-indented "key: value" / "key:" YAML into a
// tree of map[string]any (leaves are strings). Lists are not supported —
// the current schema doesn't need them.
func parseIndented(f *os.File) (map[string]any, error) {
	scanner := bufio.NewScanner(f)

	type frame struct {
		indent int
		node   map[string]any
	}

	root := map[string]any{}
	stack := []frame{{indent: -1, node: root}}

	lineNo := 0
	for scanner.Scan() {
		lineNo++
		raw := scanner.Text()

		// Strip comments and trailing whitespace.
		line := stripComment(raw)
		trimmedRight := strings.TrimRight(line, " \t")
		if strings.TrimSpace(trimmedRight) == "" {
			continue
		}

		indent := countLeadingSpaces(trimmedRight)
		content := strings.TrimSpace(trimmedRight)

		colon := strings.Index(content, ":")
		if colon == -1 {
			return nil, fmt.Errorf("line %d: expected 'key: value' or 'key:', got %q", lineNo, content)
		}
		key := strings.TrimSpace(content[:colon])
		rawVal := strings.TrimSpace(content[colon+1:])
		// isBlock must be decided on the RAW value: an explicit empty
		// string written as "" is two characters (quote, quote) and must
		// be kept as a scalar, not confused with "no value => nested
		// block starts on following lines".
		isBlock := rawVal == ""
		val := unquote(rawVal)

		// Pop stack until we find the parent whose indent is < this line's indent.
		for len(stack) > 1 && stack[len(stack)-1].indent >= indent {
			stack = stack[:len(stack)-1]
		}
		parent := stack[len(stack)-1].node

		if isBlock {
			child := map[string]any{}
			parent[key] = child
			stack = append(stack, frame{indent: indent, node: child})
		} else {
			parent[key] = val
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return root, nil
}

func stripComment(line string) string {
	inQuote := false
	for i, r := range line {
		switch r {
		case '"':
			inQuote = !inQuote
		case '#':
			if !inQuote {
				return line[:i]
			}
		}
	}
	return line
}

func countLeadingSpaces(s string) int {
	n := 0
	for _, r := range s {
		if r == ' ' {
			n++
		} else if r == '\t' {
			n += 2 // treat tabs as 2 spaces; discouraged but tolerated
		} else {
			break
		}
	}
	return n
}

func unquote(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return s[1 : len(s)-1]
	}
	return s
}

// ActionForCodec implémente l'interface soaprelay.CodecPolicy.
// Elle permet au proxy de décider de l'action à prendre sans connaître le format YAML.
func (ap AudioPolicy) ActionForCodec(codec string) string {
	rule, ok := ap.Rules[strings.ToLower(codec)]
	if !ok || rule.Action == "" {
		// Par défaut, si le codec n'est pas déclaré dans le YAML, on tente le "direct play"
		return "direct"
	}
	return rule.Action
}

// TargetCodecForCodec implémente l'interface soaprelay.CodecPolicy. Elle
// donne le format cible du transcodage (ex: "wav") pour un codec source
// donné. N'a de sens que lorsque ActionForCodec renvoie "transcode".
func (ap AudioPolicy) TargetCodecForCodec(codec string) string {
	rule, ok := ap.Rules[strings.ToLower(codec)]
	if !ok || rule.Codec == "" {
		return "wav" // valeur par défaut raisonnable, compatible avec tout renderer DLNA
	}
	return rule.Codec
}