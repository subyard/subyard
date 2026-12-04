prepare_identity_image() {
  install -d -m 0700 "$SUBYARD_OPERATOR_HOME" "$SUBYARD_CONFIG_HOME" "$SUBYARD_HOME"
  image=images:debian/13/cloud
  if [ "${SUBYARD_E2E_TYPE:-}" = system-container ]; then
    # Native init uses the configured operator home for its Incus client.
    e2e_seed_open "$STATE" subyard-e2e-debian-13-minimal-container \
      owner env HOME="$SUBYARD_OPERATOR_HOME" /usr/bin/incus || die 'cannot serve the seeded image'
    image="${seed_image:?loopback image unavailable}"
  fi
}
