#!/usr/bin/env bash
# Fetch and verify the pinned mili-tts v0.3.3 model assets.
# Usage: scripts/fetch-mili-models.sh [output-dir]
set -euo pipefail

out_dir="${1:-/models/mili}"
base="https://huggingface.co/kevinzhow/mili-tts/resolve/v0.3.3"
mkdir -p "$out_dir"

download_verify() {
  local name="$1" remote="$2" want="$3" out="$out_dir/$1"
  if [[ -f "$out" ]] && printf '%s  %s\n' "$want" "$out" | sha256sum -c - >/dev/null 2>&1; then
    return 0
  fi
  local tmp
  tmp="$(mktemp "$out.tmp.XXXXXX")"
  echo "Downloading $remote -> $name"
  curl -fsSL --retry 3 --connect-timeout 15 --max-time 180 -o "$tmp" "$base/$remote"
  if ! printf '%s  %s\n' "$want" "$tmp" | sha256sum -c -; then
    rm -f "$tmp"
    echo "SHA256 mismatch for $name" >&2
    exit 1
  fi
  mv -f "$tmp" "$out"
  chmod 0644 "$out"
}

download_verify trunk.gguf \
  'mili-tts-zh-en/mili-tts-zh-en-v0.3.0-trunk-pn1p0-q8_0.gguf' \
  '7d906c8c849f80d1bec8a5b61e368c3bcbd0ac3d2d1cdcf8dfcf5fe550d3b5a6'
download_verify suqing.film.gguf \
  'mili-tts-zh-en/mili-tts-zh-en-v0.3.0-suqing-pn1p0-q8_0.film.gguf' \
  '0bda8bbb64a0ef5a8d24eca13f08332145273f5da3faa57625a42e9263547c08'
download_verify linxi.film.gguf \
  'mili-tts-zh-en/mili-tts-zh-en-v0.3.0-linxi-pn1p0-q8_0.film.gguf' \
  '7165b0314f631c36df56e6b89367e212087c939e13638d444d749d0fd1bae85b'
download_verify luchuan.film.gguf \
  'mili-tts-zh-en/mili-tts-zh-en-v0.3.0-luchuan-pn1p0-q8_0.film.gguf' \
  '6e58988e787758a763e47332b47d80ca2c78d8492eabbaed4d6e4835bc118df6'
download_verify yomi.gguf \
  'mili-yomi-zh/mili-yomi-zh-q8_0.gguf' \
  '3b0047ca00e52fbb7b19c74f8d8ccabff23720aa92dfbd1479df695614a54003'

for doc in LICENSE NOTICE; do
  out="$out_dir/$doc"
  if [[ ! -s "$out" ]]; then
    tmp="$(mktemp "$out.tmp.XXXXXX")"
    curl -fsSL --retry 3 --connect-timeout 15 --max-time 60 -o "$tmp" "$base/$doc"
    if [[ ! -s "$tmp" ]]; then
      rm -f "$tmp"
      echo "empty document $doc" >&2
      exit 1
    fi
    mv -f "$tmp" "$out"
    chmod 0644 "$out"
  fi
done

echo "mili models ready in $out_dir"
ls -l "$out_dir"
