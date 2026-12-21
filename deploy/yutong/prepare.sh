#!/usr/bin/env bash
set -euo pipefail
umask 077

cd -- "$(dirname -- "${BASH_SOURCE[0]}")"
[[ "$(pwd -P)" == /www/longdao-yutong ]]
[[ "$(id -u)" == 0 ]]

case "${1:-}" in
    ''|--stage-images) [[ "$#" -le 1 ]] ;;
    *) printf 'Usage: bash prepare.sh [--stage-images]\n' >&2; exit 2 ;;
esac

target_socket=unix:///var/run/docker.sock
image_socket=unix:///run/longdao-docker.sock
stage_image() {
    local source="$1" target="$2" expected="$3" imported="${4:-}" actual fingerprint candidate output
    local format='{{.Os}}/{{.Architecture}} {{json .RootFS.Layers}} {{json .Config}}'
    actual="$(docker -H "$image_socket" image inspect --format '{{.Id}} {{.Os}}/{{.Architecture}}' "$source")"
    if [[ "$actual" != "$expected linux/amd64" ]]; then
        printf 'Unexpected source image: %s\n' "$source" >&2
        return 1
    fi
    fingerprint="$(docker -H "$image_socket" image inspect --format "$format" "$expected")"
    # Different Docker image stores can assign different IDs to the same image.
    for candidate in "$target" "$expected" "$imported" "$source"; do
        [[ -n "$candidate" ]] || continue
        actual="$(docker -H "$target_socket" image inspect --format "$format" "$candidate" 2>/dev/null || true)"
        if [[ "$actual" == "$fingerprint" ]]; then
            [[ "$candidate" == "$target" ]] || docker -H "$target_socket" image tag "$candidate" "$target"
            return
        fi
    done
    output="$(docker -H "$image_socket" image save "$expected" | docker -H "$target_socket" image load --quiet)"
    candidate="$(sed -n 's/^Loaded image ID: \(sha256:[0-9a-f]\{64\}\)$/\1/p' <<<"$output")"
    [[ "$candidate" =~ ^sha256:[0-9a-f]{64}$ ]]
    [[ "$(docker -H "$target_socket" image inspect --format "$format" "$candidate")" == "$fingerprint" ]]
    docker -H "$target_socket" image tag "$candidate" "$target"
}

if [[ ! -e .env ]]; then
    tmp="$(mktemp .env.XXXXXXXX)"
    trap 'rm -f -- "$tmp"' EXIT
    {
        printf 'ADMIN_EMAIL=longdao-admin@yutong.longdaoec.com\n'
        for key in ADMIN_PASSWORD POSTGRES_PASSWORD REDIS_PASSWORD JWT_SECRET TOTP_ENCRYPTION_KEY; do
            secret="$(openssl rand -hex 32)"
            printf '%s=%s\n' "$key" "$secret"
        done
        secret="$(openssl rand -base64 32)"
        printf 'SEP_EVENT_SIGNING_PRIVATE_KEY=%s\n' "$secret"
    } > "$tmp"
    ln -T -- "$tmp" .env
fi

for dir in app-data redis; do
    [[ -d "$dir" ]] || install -d -m 0700 -- "$dir"
done
# The image drops privileges before accessing PGDATA beneath this mount.
# The project directory on the host remains accessible only to root.
[[ -d postgres ]] || install -d -m 0755 -- postgres
[[ -d video-inputs ]] || install -d -m 0700 -o 1000 -g 1000 -- video-inputs

if [[ ! -e video-legacy.yml ]]; then
    tmp_video="$(mktemp video-legacy.XXXXXXXX)"
    trap 'rm -f -- "${tmp:-}" "${tmp_video:-}"' EXIT
    {
        printf 'video_legacy:\n'
        printf '  reference_dir: /app/media/video-inputs\n'
        printf '  public_base_url: https://yutong.longdaoec.com\n'
        printf '  signing_key_id: yutong-media-v1\n'
        printf '  signing_keys:\n'
        secret="$(openssl rand -base64 32)"
        printf '    yutong-media-v1: "%s"\n' "$secret"
        printf '  max_storage_bytes: 21474836480\n'
        printf '  min_free_bytes: 21474836480\n'
        printf '  upload_concurrency: 2\n'
        printf '  reference_download_concurrency: 18\n'
        printf '  download_timeout_seconds: 150\n'
        printf '  download_idle_seconds: 20\n'
    } > "$tmp_video"
    ln -T -- "$tmp_video" video-legacy.yml
fi

docker -H "$target_socket" compose --env-file .env config --quiet

if [[ "${1:-}" == --stage-images ]]; then
    stage_image ghcr.io/12456756/sub2api:2026.12.16-1 longdao-yutong/app:2026.12.16-1 sha256:b652ea4c744f20f61d6b97aa63f3ec5bd61db48b9bacfb47f5642baf32b2b287 sha256:9a23fc784984e1e2962863aafc388632ec6ec1f785197c8d14d4c0f9b661e65d
    stage_image longdao-postgres-pgvector:18.4-v0.8.1-9a8afca54e78 longdao-yutong/postgres:18.4 sha256:1ff9f6a52cd19b858488f6395f0f72b91d66d152a6a91fa30f9d283b07b9ff8c
    stage_image redis:8-alpine longdao-yutong/redis:8 sha256:55563f45704d59e891b6aa643014bb6b562abf21909a44b3b297502415b68e29
fi
