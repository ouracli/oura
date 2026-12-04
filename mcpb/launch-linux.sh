#!/bin/sh
set -eu

case "$(uname -m)" in
  aarch64 | arm64) arch=arm64 ;;
  *) arch=amd64 ;;
esac

exec "$(dirname "$0")/oura-linux-$arch" "$@"
