#!/usr/bin/env bash
# Helpers for scripts/desktop-release-smoke.sh.
#
# Sourced by the smoke script after REPO_ROOT/ARTIFACTS/WORKDIR are set. The
# functions here only read the caller's globals (DISPLAY, WINDOW_ID, ARTIFACTS)
# and never print secrets.

# Redact bearer tokens, refresh/access tokens, JWTs, KEK-looking hex and
# password assignments from anything copied out of the run.
desktop_smoke_redact() {
  sed -E \
    -e 's/(Bearer[[:space:]]+)[A-Za-z0-9._~+\/-]+/\1<redacted>/g' \
    -e 's/((access|refresh)[_-]?token["'"'"']?[=:][[:space:]]*")[^"]+/\1<redacted>/gi' \
    -e 's/eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+/<jwt-redacted>/g' \
    -e 's/((enrollment|access|refresh)[ _-]?token[^:=]*[:=][[:space:]]*)[^,[:space:]]+/\1<redacted>/gi' \
    -e 's/(password|passwd|secret|kek)["'"'"']?[=:][[:space:]]*[^ ,}"'"'"']+/\1=<redacted>/gi'
}

desktop_smoke_copy_redacted() {
  local src="$1" dst="$2"
  [[ -f "${src}" ]] || return 0
  desktop_smoke_redact <"${src}" >"${ARTIFACTS}/${dst}" || true
}

desktop_smoke_capture_ui() {
  local prefix="${1:-state}"
  if [[ -n "${DISPLAY:-}" ]] && command -v import >/dev/null 2>&1; then
    import -window root "${ARTIFACTS}/${prefix}-root.png" >/dev/null 2>&1 || true
    if [[ -n "${WINDOW_ID}" ]]; then
      import -window "${WINDOW_ID}" "${ARTIFACTS}/${prefix}-window.png" >/dev/null 2>&1 || true
      xdotool getwindowgeometry --shell "${WINDOW_ID}" >"${ARTIFACTS}/window-geometry.txt" 2>&1 || true
    fi
    {
      echo "# xdotool search --name 'Agent Mesh'"
      xdotool search --name 'Agent Mesh' 2>&1 || true
      echo
      echo "# visible windows (id name)"
      while read -r id; do
        [[ -n "${id}" ]] || continue
        printf '%s %s\n' "${id}" "$(xdotool getwindowname "${id}" 2>/dev/null || true)"
      done < <(xdotool search --onlyvisible --name '.*' 2>/dev/null || true)
    } >"${ARTIFACTS}/window-list.txt" 2>&1 || true
  fi
}

desktop_smoke_pick_port() {
  local port
  for _ in $(seq 1 100); do
    port=$((20000 + RANDOM % 20000))
    if ! (exec 3<>"/dev/tcp/127.0.0.1/${port}") 2>/dev/null; then
      printf '%s\n' "${port}"
      return 0
    fi
  done
  return 1
}

# The login screen's primary button is a large solid blue rectangle. Counting
# those pixels tells us whether the login UI is still on screen without OCR.
desktop_smoke_blue_pixels() {
  local img="$1"
  convert "${img}" -fuzz 8% -fill '#ff00ff' -opaque 'rgb(37,99,235)' \
    -format %c histogram:info:- 2>/dev/null |
    awk '/#FF00FF/{gsub(/^[[:space:]]+/, ""); split($0, a, ":"); print a[1]; found=1} END{if(!found) print 0}'
}

desktop_smoke_login_screen_visible() {
  local img="$1" count
  command -v convert >/dev/null 2>&1 || return 1
  count="$(desktop_smoke_blue_pixels "${img}" | head -1)"
  [[ "${count:-0}" -gt 5000 ]]
}

desktop_smoke_cleanup() {
  local status=$?
  set +e
  [[ "${FAILED}" == "0" && "${status}" == "0" ]] || FAILED=1
  if [[ "${FAILED}" != "0" ]]; then
    desktop_smoke_capture_ui "failure" || true
  fi
  if [[ -n "${DESKTOP_PID}" ]] && kill -0 "${DESKTOP_PID}" 2>/dev/null; then
    kill "${DESKTOP_PID}" 2>/dev/null || true
    wait "${DESKTOP_PID}" 2>/dev/null || true
  fi
  if [[ -n "${HUB_PID}" ]] && kill -0 "${HUB_PID}" 2>/dev/null; then
    kill "${HUB_PID}" 2>/dev/null || true
    wait "${HUB_PID}" 2>/dev/null || true
  fi
  if [[ -n "${XVFB_PID}" ]] && kill -0 "${XVFB_PID}" 2>/dev/null; then
    kill "${XVFB_PID}" 2>/dev/null || true
    wait "${XVFB_PID}" 2>/dev/null || true
  fi
  [[ -n "${WORKDIR}" ]] && desktop_smoke_copy_redacted "${WORKDIR}/hub.log" "hub.log"
  [[ -n "${WORKDIR}" ]] && desktop_smoke_copy_redacted "${WORKDIR}/desktop.log" "desktop.log"
  [[ -n "${WORKDIR}" ]] && desktop_smoke_copy_redacted "${WORKDIR}/xvfb.log" "xvfb.log"
  [[ -n "${WORKDIR}" ]] && desktop_smoke_copy_redacted "${WORKDIR}/download.log" "download.log"
  if [[ "${DB_CREATED}" == "1" ]]; then
    if [[ "${SMOKE_KEEP}" == "1" ]]; then
      log "keeping disposable database ${DB_NAME} (SMOKE_KEEP=1)"
    else
      psql "${SMOKE_PG_URL}" -v ON_ERROR_STOP=1 -q \
        -c "DROP DATABASE IF EXISTS \"${DB_NAME}\" WITH (FORCE)" >/dev/null 2>&1 ||
        warn "could not drop database ${DB_NAME}"
    fi
  fi
  if [[ "${SMOKE_KEEP}" == "1" ]]; then
    log "keeping work directory ${WORKDIR} (SMOKE_KEEP=1)"
  else
    rm -rf "${WORKDIR}"
  fi
  if [[ "${FAILED}" != "0" ]]; then
    log "artifacts: ${ARTIFACTS}"
    exit 1
  fi
  log "artifacts: ${ARTIFACTS}"
}
