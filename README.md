/!\ Abondonned see https://github.com/SupraDolph/airbridge witch is more powerfull.





## Context: Breathing New Life into Aging Hardware

Many network amplifiers (such as older Harman Kardon, Denon, Marantz, or Yamaha models) deliver exceptional audio quality but lack support for modern streaming codecs (like **Opus** or **Vorbis**) delivered by modern media servers (like Jellyfin) and mobile controllers (like Symfonium).

Rather than replacing the amplifier or running a heavy, fully stateful DLNA server simulation that constantly falls out of sync, this project acts as a lightweight, stateless **application proxy**:

* It discovers your physical AVR via SSDP and exposes a virtual device on your network.
* It relays core transport and control commands (`Play`, `Pause`, `Stop`, `Seek`, `Volume`) byte-for-byte, leaving the physical amplifier as the single source of truth for device state.
* When an unsupported audio stream is requested (`SetAVTransportURI`), it intercepts the URL and transparently transcodes it on the fly using **FFmpeg** into a format the older hardware natively understands (such as LPCM/WAV).

---

## Configuration Reference (`config/config.yaml`)

The proxy is driven by a simple YAML configuration file parsed via a lightweight, dependency-free parser. Keep indentation strict (2 spaces) and avoid advanced YAML features like anchors or multiline strings.

### Global Settings

* **`listen.interface`**: Bind address for the proxy's internal HTTP server and SSDP announcer. Leave empty (`""`) to bind to all interfaces.
* **`listen.http_port`**: The HTTP port exposed by the proxy (default is `8200`).
* **`network.interface`**: Pins outgoing and incoming SSDP multicast traffic to a specific network interface (e.g., `eth0` or `en0`). Essential on multi-homed hosts to prevent silent discovery failures.

### Renderer Parameters (`renderers.<Name>`)

Each block under `renderers` defines a distinct virtual DLNA device exposed to your local network. You can configure multiple renderers by adding multiple keys under this section:

* **`uuid`**: Set to `auto` to deterministically generate a stable UUID based on the renderer's name, or provide a custom RFC 4122 UUID string.
* **`target.ip`**: The local IP address of your physical, legacy DLNA amplifier. The proxy automatically discovers its active ports and control URLs.
* **`discovery.mode`**: Controls how the proxy locates the physical hardware:
* `auto`: Attempts SSDP discovery first, falling back to an explicit `description_url` if defined.
* `ssdp`: Strictly relies on SSDP multicast discovery.
* `direct`: Skips SSDP entirely and fetches the device description directly from a specified URL (useful if the AVR's multicast response is disabled or unreliable).


* **`audio.<codec>`**: Defines rules per audio format (e.g., `opus`, `vorbis`, `flac`, `mp3`, `aac`, `alac`, `pcm`):
* `action`: Set to `transcode` to route through FFmpeg or `direct` to pass through untouched.
* `codec`: The target output format expected by the physical amplifier (e.g., `lpcm`).


* **`audio.max_samplerate`**: Optional ceiling for output sample rate (e.g., `"48000"`).
* **`audio.max_bitdepth`**: Optional ceiling for bit depth (e.g., `"16"`).

#### Example: Managing Multiple Renderers

You can run multiple virtual proxies side-by-side on the same instance by declaring them separately:

```yaml
renderers:
  AVR171:
    uuid: auto
    target:
      ip: 192.168.0.30
    audio:
      opus:
        action: transcode
        codec: lpcm

  LivingRoomYamaha:
    uuid: auto
    target:
      ip: 192.168.0.40
    audio:
      opus:
        action: transcode
        codec: wav

```

---

## Quickstart & Production Deployment

### 1. Clone or Update via Git

Clone the repository into your deployment directory (e.g., `/opt/dlna-proxy`), which also serves as your base path for future updates via `git pull`:

```bash
git clone https://github.com/supradolph/dlna-transcoding-proxy.git /opt/dlna-proxy
cd /opt/dlna-proxy
docker build -t dlna-transcoding-proxy:latest .

```

*(To update later, simply run `git pull` inside this folder).*

### 2. Prepare Configuration

Copy the configuration template and populate your amplifier's local IP address:

```bash
cp config/config.example.yaml config/config.yaml
nano config/config.yaml

```

### 3. Docker Compose (Production Setup)

Because SSDP relies on UDP multicast discovery, the container **must** share the host's network stack (`network_mode: host`) to see local devices and be reachable by controllers like Symfonium.

For a production environment, ensure your log level is set appropriately (avoiding noisy `debug` mode) and make use of the built-in healthcheck.

#### What is a Healthcheck?

A **healthcheck** is an automated instruction executed periodically by Docker inside the container to verify that the application is running correctly and responding to requests. If it fails consecutively, Docker can flag the container as unhealthy, allowing monitoring tools or orchestration platforms to react.

```yaml
version: '3.8'

services:
  dlna-proxy:
#Only if not built at step 1
#    build:
#      context: /opt/dlna-proxy
#      dockerfile: Dockerfile
  image: dlna-transcoding-proxy:latest

    container_name: dlna-transcoding-proxy
    restart: unless-stopped
    network_mode: host
    volumes:
      - /opt/dlna-proxy/config/config.yaml:/app/config/config.yaml:ro
    environment:
      - LOG_LEVEL=info  # Keep logs clean in production (avoid 'debug')
    healthcheck:
      test: ["CMD", "wget", "--spider", "-q", "http://127.0.0.1:8200/"]
      interval: 30s
      timeout: 5s
      retries: 3
      start_period: 10s

```

Deploy or update the stack with:

```bash
docker compose up -d --build

```
## Acknowledgments & AI Assistance

Parts of this project, including code structure, documentation, and tooling scripts, were developed with the assistance of AI (LLMs). The architecture, logic, and implementation details have been reviewed, tested, and validated by the author.

## License

MIT
