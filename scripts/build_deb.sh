#!/usr/bin/env bash
set -e

VERSION="1.0.0"
ARCH="amd64"
DIST_DIR="dist"

echo "🔨 Building HydraStream Go & Rust Engine binaries..."
if command -v cargo >/dev/null 2>&1; then
    cargo build --release --manifest-path crates/hydra-engine/Cargo.toml
fi
mkdir -p bin "${DIST_DIR}"
go build -ldflags="-s -w" -o bin/hydrastream ./cmd/hydrastream

pack_deb_archive() {
    local build_root="$1"
    local output_deb="$2"

    if command -v dpkg-deb >/dev/null 2>&1; then
        dpkg-deb --build "${build_root}" "${output_deb}"
    else
        local tmp_ar="/tmp/hydra_ar_$$"
        rm -rf "${tmp_ar}"
        mkdir -p "${tmp_ar}"
        echo "2.0" > "${tmp_ar}/debian-binary"
        tar --owner=0 --group=0 -czf "${tmp_ar}/control.tar.gz" -C "${build_root}/DEBIAN" .
        tar --owner=0 --group=0 -czf "${tmp_ar}/data.tar.gz" --exclude='./DEBIAN' -C "${build_root}" .
        (cd "${tmp_ar}" && ar rcs "../hydra_pkg.deb" debian-binary control.tar.gz data.tar.gz)
        mv /tmp/hydra_pkg.deb "${output_deb}"
        rm -rf "${tmp_ar}"
    fi
}

build_variant_deb() {
    local pkg_name="$1"
    local conflicts_pkg="$2"
    local role="$3"
    local nats_default="$4"
    local env_file_name="$5"
    local svc_name="$6"
    local summary="$7"

    local root="/tmp/${pkg_name}_deb_build"
    rm -rf "${root}"
    mkdir -p "${root}/DEBIAN"
    mkdir -p "${root}/opt/hydrastream/bin"
    mkdir -p "${root}/opt/hydrastream/samples"
    mkdir -p "${root}/opt/hydrastream/recordings"
    mkdir -p "${root}/etc/hydrastream"
    mkdir -p "${root}/etc/systemd/system"

    cp bin/hydrastream "${root}/opt/hydrastream/"
    if [ -f target/release/hydra-engine ]; then
        cp target/release/hydra-engine "${root}/opt/hydrastream/bin/"
    elif [ -f bin/hydra-engine ]; then
        cp bin/hydra-engine "${root}/opt/hydrastream/bin/"
    fi
    cp -r samples/* "${root}/opt/hydrastream/samples/" 2>/dev/null || true

    # Persistent upgrade-safe environment configuration
    cat << EOF > "${root}/etc/hydrastream/${env_file_name}"
CLUSTER_ROLE=${role}
PORT=8080
WSP_PORT=8085
RTSP_RELAY_PORT=8554
DISCOVERY_UDP_PORT=40400
NATS_URL=${nats_default}
CLOUD_FAILOVER_SPOOL_DIR=/opt/hydrastream/recordings
JWT_SECRET=hydravms-enterprise-secure-jwt-signing-key-32b-secret
EOF

    echo "/etc/hydrastream/${env_file_name}" > "${root}/DEBIAN/conffiles"

    cat << EOF > "${root}/etc/systemd/system/${svc_name}.service"
[Unit]
Description=${summary}
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=root
WorkingDirectory=/opt/hydrastream
EnvironmentFile=-/etc/hydrastream/${env_file_name}
ExecStart=/opt/hydrastream/hydrastream
Restart=always
RestartSec=3
LimitNOFILE=65536

[Install]
WantedBy=multi-user.target
EOF

    cat << EOF > "${root}/DEBIAN/control"
Package: ${pkg_name}
Version: ${VERSION}
Section: video
Priority: optional
Architecture: ${ARCH}
Depends: ffmpeg
Conflicts: ${conflicts_pkg}
Maintainer: Hydra Vision Team <contact@hydrastream.io>
Description: ${summary}
 High-throughput Zero-Copy RTSP/RTMP ingest, multi-disk JBOD/Mirror/XOR-Parity
 archive storage, 40400/UDP auto-discovery, RTSP retransmission (:8554) and Cloud S3 Failover.
EOF

    cat << EOF > "${root}/DEBIAN/postinst"
#!/bin/sh
set -e
chmod +x /opt/hydrastream/hydrastream
[ -f /opt/hydrastream/bin/hydra-engine ] && chmod +x /opt/hydrastream/bin/hydra-engine || true
systemctl daemon-reload || true
systemctl enable --now ${svc_name}.service || true
echo "✅ ${pkg_name} (${role}) active on :8080 (UDP discovery :40400, RTSP relay :8554)"
EOF
    chmod 755 "${root}/DEBIAN/postinst"

    cat << EOF > "${root}/DEBIAN/prerm"
#!/bin/sh
set -e
systemctl stop ${svc_name}.service || true
systemctl disable ${svc_name}.service || true
EOF
    chmod 755 "${root}/DEBIAN/prerm"

    cat << 'EOF' > "${root}/DEBIAN/postrm"
#!/bin/sh
set -e
systemctl daemon-reload || true
EOF
    chmod 755 "${root}/DEBIAN/postrm"

    local out="${DIST_DIR}/${pkg_name}_${VERSION}_${ARCH}.deb"
    pack_deb_archive "${root}" "${out}"
    rm -rf "${root}"
    echo "🎉 Built ${out}"
}

echo "📦 Packaging 1/2: Master Data Plane (hydrastream-master)..."
build_variant_deb \
    "hydrastream-master" \
    "hydra-recording-server" \
    "master" \
    "nats://localhost:4222" \
    "hydrastream.env" \
    "hydrastream" \
    "HydraStream Master Data Plane & Cluster Coordinator"

echo "📦 Packaging 2/2: Standalone Plug-and-Play Recording Server (hydra-recording-server)..."
build_variant_deb \
    "hydra-recording-server" \
    "hydrastream-master" \
    "slave" \
    "auto" \
    "recording-server.env" \
    "hydra-recording-server" \
    "Hydra Recording Server (Plug-and-Play NATS Auto-Join, Multi-Disk Parity & RTSP Relay)"

ls -lh "${DIST_DIR}"/*.deb
