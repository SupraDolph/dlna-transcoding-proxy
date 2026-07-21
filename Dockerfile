# --- Étape 1 : Compilation du binaire Go ---
FROM --platform=$BUILDPLATFORM golang:1.24-alpine AS builder

WORKDIR /app

# Copie des fichiers de dépendances
COPY go.mod go.sum ./
RUN go mod download

# Copie du code source
COPY . .

# Compilation statique pour éviter les problèmes de dépendances C (CGO_ENABLED=0)
# TARGETOS et TARGETARCH sont automatiquement injectés par Docker Buildx pour le multi-arch
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -o /dlna-transcoding-proxy ./cmd/proxy

# --- Étape 2 : Image finale légère ---
FROM alpine:3.20

# Installation de FFmpeg explicitement contrôlé via les packages Alpine
RUN apk add --no-cache ffmpeg ca-certificates

# Création d'un utilisateur non-root pour la sécurité
RUN addgroup -S appgroup && adduser -S appuser -G appgroup

WORKDIR /app

# Copie du binaire compilé depuis l'étape 1
COPY --from=builder /dlna-transcoding-proxy /app/dlna-transcoding-proxy

# Copie du dossier de configuration exemple (ajuste selon ton arborescence)
COPY config/config.example.yaml /app/config/config.example.yaml

# Attribution des droits à l'utilisateur non-root
RUN chown -R appuser:appgroup /app

USER appuser

# Exposition du port HTTP du proxy (informatif, requis avec network_mode: host)
EXPOSE 8200

ENTRYPOINT ["/app/dlna-transcoding-proxy", "-config", "/app/config/config.yaml"]