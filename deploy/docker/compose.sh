#!/usr/bin/env sh
set -eu

script_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)

die() {
  echo "compose: $*" >&2
  exit 1
}

[ "$#" -ge 2 ] || die "usage: compose.sh local <docker compose arguments>"
[ "$1" = local ] || die "profile must be local"
shift

runtime_uid=$(id -u)
runtime_gid=$(id -g)
[ "${runtime_uid}" -ne 0 ] || die "refusing to run Subrouter as root; invoke this script as a non-root user"

secret_dir="${SUBROUTER_DOCKER_SECRET_DIR:-${script_dir}/secrets}"
state_dir="${SUBROUTER_DOCKER_STATE_DIR:-${script_dir}/state}"
[ ! -L "${secret_dir}" ] || die "secret directory must not be a symlink: ${secret_dir}"
[ ! -L "${state_dir}" ] || die "state directory must not be a symlink: ${state_dir}"
[ -d "${secret_dir}" ] || die "secret directory is missing; run ${script_dir}/init-secrets.sh"
[ ! -L "${state_dir}/local" ] || die "local state directory must not be a symlink: ${state_dir}/local"
[ -d "${state_dir}/local" ] || die "state directory is missing; run ${script_dir}/init-secrets.sh"
[ -w "${state_dir}/local" ] || die "state directory is not writable by UID ${runtime_uid}: ${state_dir}/local"
secret_dir=$(CDPATH='' cd -- "${secret_dir}" && pwd)
state_dir=$(CDPATH='' cd -- "${state_dir}" && pwd)

for name in proxy-token admin-token account-import-token; do
  path="${secret_dir}/${name}"
  [ ! -L "${path}" ] || die "secret must not be a symlink: ${path}"
  [ -f "${path}" ] && [ -s "${path}" ] || die "secret is missing or empty: ${path}"
  [ -r "${path}" ] || die "secret is not readable by UID ${runtime_uid}: ${path}"
done

export SUBROUTER_DOCKER_UID="${runtime_uid}"
export SUBROUTER_DOCKER_GID="${runtime_gid}"
export SUBROUTER_DOCKER_SECRET_DIR="${secret_dir}"
export SUBROUTER_DOCKER_STATE_DIR="${state_dir}"

exec docker compose -f "${script_dir}/compose.yaml" --profile local "$@"
