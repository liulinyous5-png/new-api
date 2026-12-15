#!/bin/sh
# Extract the client identity once on the host, before mounting the data directory.
set -eu
umask 077
export LC_ALL=C

fail() {
    printf '%s\n' "$1" >&2
    exit 1
}

[ "$#" -ge 1 ] && [ "$#" -le 2 ] || fail "Usage: sh $0 IMAGE[:TAG] [DATA_DIR]"
case $1 in ''|-*) fail "Invalid image name" ;; esac
data=${2:-./data}
case $data in -*) data=./$data ;; esac
while [ "$data" != "/" ] && [ "${data%/}" != "$data" ]; do data=${data%/}; done
[ ! -L "$data" ] || fail "Refusing a symlinked data directory"
mkdir -p "$data"
CDPATH='' cd -P "$data"
[ ! -e tailin ] && [ ! -L tailin ] || fail "Refusing to replace existing tailin path"

stage=$(mktemp -d ./.tailin.XXXXXXXX)
container=
installing=false
cleanup() {
    if [ "$installing" = true ]; then
        rm -f tailin/client.crt tailin/client.key
        rmdir tailin
    fi
    rm -rf "$stage"
    if [ -n "$container" ]; then
        docker rm -v "$container" >/dev/null
    fi
}
trap cleanup 0
trap 'exit 1' HUP INT TERM

container=$(docker create --pull=never --network none --entrypoint /bin/false "$1")
for file in client.crt client.key; do
    docker cp "$container:/etc/new-api/tailin/$file" "$stage/$file"
    [ ! -L "$stage/$file" ] && [ -f "$stage/$file" ] || fail "Expected a regular $file"
    chmod 600 "$stage/$file"
done

cert=$stage/client.crt
openssl x509 -in "$cert" -noout -checkend 0 >/dev/null || fail "Expired or invalid certificate"
start=$(openssl x509 -in "$cert" -noout -startdate)
# GNU and BSD date use different options to parse OpenSSL's UTC timestamp.
since=$(date -u -d "${start#*=}" +%s 2>/dev/null || date -u -j -f '%b %e %T %Y %Z' "${start#*=}" +%s)
[ "$since" -le "$(date -u +%s)" ] || fail "Certificate is not yet valid"
cert_pub=$(openssl x509 -in "$cert" -noout -pubkey)
key_pub=$(openssl pkey -in "$stage/client.key" -passin pass: -pubout 2>/dev/null) || fail "Invalid or encrypted private key"
[ -n "$cert_pub" ] && [ "$cert_pub" = "$key_pub" ] || fail "Certificate and key do not match"

# Reserve the destination exclusively even if another migration ran during validation.
mkdir -m 700 tailin
installing=true
mv "$cert" "$stage/client.key" tailin/
installing=false
printf '%s\n' "Installed the Tailin client identity in $data/tailin"
