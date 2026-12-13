#!/usr/bin/env bash
# Linux gateway rehearsal. The outer process enters private mount and network
# namespaces before the inner process creates interfaces or installs rules.
set -euo pipefail
umask 077
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}/../.." && pwd -P)
if (($# == 0)); then
  unshare --mount --net --propagation private /bin/bash "$root/scripts/tests/test-recovery-gateway.sh" --isolated "$$"
  exit
fi
[[ $# == 2 && "$1" == --isolated && "$2" == "$PPID" ]]
parent_net=$(readlink "/proc/$2/ns/net")
parent_mount=$(readlink "/proc/$2/ns/mnt")
[[ $(readlink /proc/self/ns/net) != "$parent_net" && $(readlink /proc/self/ns/mnt) != "$parent_mount" ]]
mount -t tmpfs -o mode=755 tmpfs /run
fixture=$(mktemp -d /run/dr-wireguard.XXXXXXXX)

for host in runner gateway target; do
  ip netns add "$host"
  ip -n "$host" link set lo up
done
in_host() {
  local host=$1
  shift
  ip netns exec "$host" "$@"
}
ip link add ran-wan type veth peer name gw-wan
ip link add target-nic type veth peer name gw-private
ip link set ran-wan netns runner
ip link set gw-wan netns gateway
ip link set gw-private netns gateway
ip link set target-nic netns target
ip -n gateway link set gw-wan name eth0
ip -n gateway link set gw-private name ens10
for pair in 'runner ran-wan 198.51.100.1/29' 'gateway eth0 198.51.100.2/29' \
  'gateway ens10 10.77.0.5/24' 'target target-nic 10.77.0.9/24'; do
  read -r host link addr <<<"$pair"
  ip -n "$host" address add "$addr" dev "$link"
  ip -n "$host" link set "$link" up
done
ip -n gateway address add 10.77.0.1/32 dev ens10
ip -n runner address add 203.0.113.70/32 dev lo
ip -n runner address add 203.0.113.71/32 dev lo
ip -n gateway route add 203.0.113.64/26 via 198.51.100.1 dev eth0
in_host gateway sysctl -qw net.ipv4.ip_forward=1
for host in runner gateway; do
  wg genkey >"$fixture/$host.key"
  ip -n "$host" link add wg-recovery type wireguard
done
runner_pub=$(wg pubkey <"$fixture/runner.key")
gateway_pub=$(wg pubkey <"$fixture/gateway.key")
in_host runner wg set wg-recovery private-key "$fixture/runner.key" peer "$gateway_pub" \
  allowed-ips 10.77.0.0/24 endpoint 198.51.100.2:51820
in_host gateway wg set wg-recovery listen-port 51820 private-key "$fixture/gateway.key" peer "$runner_pub" \
  allowed-ips 10.76.0.1/32
rm -- "$fixture/runner.key" "$fixture/gateway.key"
ip -n runner address add 10.76.0.1/32 dev wg-recovery
ip -n gateway address add 10.76.0.2/32 dev wg-recovery
for host in runner gateway; do ip -n "$host" link set dev wg-recovery mtu 1380 up; done
ip -n runner route add 10.77.0.0/24 dev wg-recovery
ip -n gateway route add 10.76.0.1/32 dev wg-recovery
in_host runner ip -j -details link show dev wg-recovery |
  jq -e '.[0].linkinfo.info_kind=="wireguard"' >/dev/null
in_host runner ip -j -4 route get 10.77.0.5 from 10.76.0.1 |
  jq -e '.[0] | .from=="10.76.0.1" and .dst=="10.77.0.5" and .dev=="wg-recovery" and (has("gateway")|not)' >/dev/null
in_host gateway nft -f "$root/docs/dr/examples/independent-recovery/recovery-gateway.nft"
probe_gid=$(id -g nobody)
in_host runner sysctl -qw "net.ipv4.ping_group_range=$probe_gid $probe_gid"
in_host runner runuser -u nobody -- setpriv --no-new-privs \
  ping -n -I 10.76.0.1 -c 1 -W 2 10.77.0.5 >/dev/null

cat >"$fixture/respond.sh" <<'BASH'
#!/usr/bin/env bash
while IFS= read -r line && [[ "$line" != $'\r' ]]; do :; done
printf 'HTTP/1.1 200 OK\r\nContent-Length: 9\r\nConnection: close\r\n\r\nsynthetic'
BASH
ip netns exec target systemd-socket-activate --listen=10.77.0.9:50000 --listen=10.77.0.9:50001 \
  --accept --inetd /bin/bash "$fixture/respond.sh" >"$fixture/target.log" 2>&1 &
target_listener=$!
ip netns exec runner systemd-socket-activate --listen=10.76.0.1:443 --listen=10.76.0.1:25 \
  --listen=203.0.113.70:443 --listen=203.0.113.71:443 --accept --inetd \
  /bin/bash "$fixture/respond.sh" >"$fixture/runner.log" 2>&1 &
runner_listener=$!
trap 'kill "$target_listener" "$runner_listener" 2>/dev/null || true' EXIT
for _ in {1..100}; do
  if [[ $(in_host runner ss -H -ltn | wc -l) -eq 4 && $(in_host target ss -H -ltn | wc -l) -eq 2 ]]; then break; fi
  sleep .05
done
fetch() {
  local host=$1 endpoint=$2
  shift 2
  in_host "$host" curl --disable --silent --fail --noproxy '*' --max-time 2 "$@" "http://$endpoint"
}
[[ $(fetch runner 10.77.0.9:50000 --interface 10.76.0.1) == synthetic ]]
if fetch runner 10.77.0.9:50001 --interface 10.76.0.1; then exit 1; fi
ip -n target route add default via 10.77.0.1 dev target-nic
[[ $(fetch target 10.76.0.1:443) == synthetic && $(fetch target 203.0.113.70:443) == synthetic ]]
if fetch target 203.0.113.71:443 || fetch target 10.76.0.1:25; then exit 1; fi
printf 'WireGuard routed maintenance and allowed only the approved target egress in the Linux fixture.\n'
