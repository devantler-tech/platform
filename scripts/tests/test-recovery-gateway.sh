#!/usr/bin/env bash
# Linux gateway rehearsal. The outer process enters private mount and network
# namespaces before the inner process creates interfaces or installs rules.
set -Eeuo pipefail
umask 077
root=$(CDPATH='' cd -- "${BASH_SOURCE[0]%/*}/../.." && pwd -P)
if (($# == 0)); then
  unshare --mount --net --propagation private /bin/bash "$root/scripts/tests/test-recovery-gateway.sh" --isolated "$$"
  exit
fi
[[ $# == 2 && "$1" == --isolated && "$2" == "$PPID" ]]
trap 'printf "Recovery gateway fixture failed at line %s\n" "$LINENO" >&2' ERR
parent_net=$(readlink "/proc/$2/ns/net")
parent_mount=$(readlink "/proc/$2/ns/mnt")
[[ $(readlink /proc/self/ns/net) != "$parent_net" && $(readlink /proc/self/ns/mnt) != "$parent_mount" ]]
# Model hosted Linux, where the private runtime mount overlays the system tmpfs.
if [[ $(stat -f -c %T -- /run) != tmpfs ]]; then
  mount -t tmpfs -o mode=755 tmpfs /run
fi
mount -t tmpfs -o mode=755 tmpfs /run
fixture=$(mktemp -d /run/dr-wireguard.XXXXXXXX)
# Ubuntu confines wg key-file access to /etc/wireguard. Hide the host's
# directory behind a private tmpfs before writing any synthetic key.
keys=/etc/wireguard
[[ -d "$keys" && ! -L "$keys" ]]
mount -t tmpfs -o mode=0700,nosuid,nodev,noexec tmpfs "$keys"

for host in runner gateway target caller; do
  ip netns add "$host"
  ip -n "$host" link set lo up
done
in_host() {
  local host=$1
  shift
  ip netns exec "$host" "$@"
}
ip link add ran-wan type veth peer name gw-wan
ip link add caller-wan type veth peer name gw-caller
ip link add target-nic type veth peer name gw-private
ip link set ran-wan netns runner
ip link set gw-wan netns gateway
ip link set caller-wan netns caller
ip link set gw-caller netns gateway
ip link set gw-private netns gateway
ip link set target-nic netns target
ip -n gateway link add eth0 type bridge
for port in gw-wan gw-caller; do
  ip -n gateway link set "$port" master eth0 up
done
ip -n gateway link set gw-private name ens10
for pair in 'runner ran-wan 198.51.100.1/29' 'gateway eth0 198.51.100.2/29' \
  'caller caller-wan 198.51.100.3/29' \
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
for host in runner gateway caller; do
  wg genkey >"$keys/$host.key"
  ip -n "$host" link add wg-recovery type wireguard
done
runner_pub=$(wg pubkey <"$keys/runner.key")
gateway_pub=$(wg pubkey <"$keys/gateway.key")
caller_pub=$(wg pubkey <"$keys/caller.key")
in_host runner wg set wg-recovery private-key "$keys/runner.key" peer "$gateway_pub" \
  allowed-ips 10.77.0.0/24,10.76.0.3/32 endpoint 198.51.100.2:51820 persistent-keepalive 25
in_host gateway wg set wg-recovery listen-port 51820 private-key "$keys/gateway.key" peer "$runner_pub" \
  allowed-ips 10.76.0.1/32 peer "$caller_pub" allowed-ips 10.76.0.3/32
# Give the synthetic caller a wider route than production to exercise the gateway deny rule.
in_host caller wg set wg-recovery private-key "$keys/caller.key" peer "$gateway_pub" \
  allowed-ips 10.76.0.1/32,10.77.0.0/24 endpoint 198.51.100.2:51820
rm -- "$keys/runner.key" "$keys/gateway.key" "$keys/caller.key"
ip -n runner address add 10.76.0.1/32 dev wg-recovery
ip -n gateway address add 10.76.0.2/32 dev wg-recovery
ip -n caller address add 10.76.0.3/32 dev wg-recovery
in_host gateway nft -f "$root/docs/dr/examples/independent-recovery/recovery-gateway.nft"
for host in gateway runner caller; do ip -n "$host" link set dev wg-recovery mtu 1380 up; done
ip -n runner route add 10.77.0.0/24 dev wg-recovery
ip -n runner route add 10.76.0.3/32 dev wg-recovery
ip -n gateway route add 10.76.0.1/32 dev wg-recovery
ip -n gateway route add 10.76.0.3/32 dev wg-recovery
ip -n caller route add 10.76.0.1/32 dev wg-recovery
ip -n caller route add 10.77.0.0/24 dev wg-recovery
in_host runner ip -j -details link show dev wg-recovery |
  jq -e '.[0].linkinfo.info_kind=="wireguard"' >/dev/null
in_host runner ip -j -4 route get 10.77.0.5 from 10.76.0.1 |
  jq -e '.[0] | .from=="10.76.0.1" and .dst=="10.77.0.5" and .dev=="wg-recovery" and (has("gateway")|not)' >/dev/null

# The runner must establish the tunnel before the caller sends its first request.
endpoint=
for _ in {1..300}; do
  endpoint=$(in_host gateway wg show wg-recovery endpoints | awk -v peer="$runner_pub" '$1 == peer {print $2}')
  [[ "$endpoint" == 198.51.100.1:* ]] && break
  sleep .05
done
[[ "$endpoint" == 198.51.100.1:* ]]

# Send a packet from an unapproved public source before opening the caller tunnel.
ip -n caller address add 198.51.100.4/32 dev caller-wan
ip -n caller route add 198.51.100.2/32 dev caller-wan src 198.51.100.4
in_host caller bash -c 'printf synthetic >/dev/udp/198.51.100.2/51820'
ip -n caller route del 198.51.100.2/32 dev caller-wan
ip -n caller address del 198.51.100.4/32 dev caller-wan
in_host gateway nft -j list counter inet platform_recovery_gateway denied_wireguard |
  jq -e 'any(.nftables[]; .counter.packets == 1)' >/dev/null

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
if fetch caller 10.76.0.1:443 || fetch caller 10.77.0.9:50000; then exit 1; fi
probe_gid=$(id -g nobody)
in_host runner sysctl -qw "net.ipv4.ping_group_range=$probe_gid $probe_gid"
in_host runner runuser -u nobody -- setpriv --no-new-privs \
  ping -n -I 10.76.0.1 -c 1 -W 2 10.77.0.5 >/dev/null
[[ $(fetch runner 10.77.0.9:50000 --interface 10.76.0.1) == synthetic ]]
if fetch runner 10.77.0.9:50001 --interface 10.76.0.1; then exit 1; fi
ip -n target route add default via 10.77.0.1 dev target-nic
[[ $(fetch target 10.76.0.1:443) == synthetic && $(fetch target 203.0.113.70:443) == synthetic ]]
if fetch target 203.0.113.71:443 || fetch target 10.76.0.1:25; then exit 1; fi
mkdir -m 0755 /run/sshd
bash "$root/scripts/tests/test-recovery-runner-transport.sh" --wireguard
printf 'WireGuard admitted only the private caller trigger, maintenance traffic and approved target egress.\n'

# Exercise the worker UID rule against synthetic metadata served outside the runner.
ip link add runner-meta type veth peer name mock-metadata
ip link set runner-meta netns runner
ip link set mock-metadata netns caller
ip -n runner address add 192.0.2.5/30 dev runner-meta
ip -n caller address add 192.0.2.6/30 dev mock-metadata
ip -n runner link set runner-meta up
ip -n caller link set mock-metadata up
ip -n caller address add 169.254.169.254/32 dev lo
ip -n runner -6 address add 2001:db8:20::1/64 dev runner-meta nodad
ip -n caller -6 address add 2001:db8:20::3/64 dev mock-metadata nodad
ip -n caller -6 address add fd00:ec2::254/128 dev lo nodad
ip -n runner -6 route add fd00:ec2::254/128 via 2001:db8:20::3 dev runner-meta
ip -n runner route add 169.254.169.254/32 via 192.0.2.6 dev runner-meta
ip link add guest-imds type veth peer name runner-imds
ip link set guest-imds netns target
ip link set runner-imds netns runner
ip -n target address add 192.0.2.2/30 dev guest-imds
ip -n runner address add 192.0.2.1/30 dev runner-imds
ip -n target link set guest-imds up
ip -n runner link set runner-imds up
ip -n target route add 169.254.169.254/32 via 192.0.2.1 dev guest-imds
ip -n caller route add 192.0.2.0/30 via 192.0.2.5 dev mock-metadata
in_host runner sysctl -qw net.ipv4.ip_forward=1
in_host caller systemd-socket-activate --listen=169.254.169.254:8080 --listen='[fd00:ec2::254]:8080' \
  --accept --inetd /bin/bash "$fixture/respond.sh" >"$fixture/metadata.log" 2>&1 &
metadata_listener=$!
trap 'kill "$target_listener" "$runner_listener" "$metadata_listener" 2>/dev/null || true' EXIT
for _ in {1..100}; do
  if [[ $(in_host caller ss -H -ltn 'sport = :8080' | wc -l) -eq 2 ]]; then break; fi
  sleep .05
done
if [[ $(in_host caller ss -H -ltn 'sport = :8080' | wc -l) -ne 2 ]]; then
  cat -- "$fixture/metadata.log" >&2
  exit 1
fi
[[ $(fetch runner 169.254.169.254:8080 --show-error) == synthetic ]]
[[ $(fetch target 169.254.169.254:8080) == synthetic ]]

runtime=${RECOVERY_TEST_RUNTIME_ROOT:-$root}
sed -e 's/"platform-recovery-runner"/61001/g' -e 's/"platform-recovery-agent"/61002/g' \
  "$runtime/docs/dr/examples/independent-recovery/runner-imds.nft" >"$fixture/runner-imds.nft"
metadata_rules() {
  in_host runner nft -j list table inet platform_recovery_identity |
    jq -ce '[.nftables[] | .rule | select(.!=null) | del(.handle)] | select(length==6)'
}
in_host runner nft -f "$fixture/runner-imds.nft"
installed_rules=$(metadata_rules)
in_host runner nft -f "$fixture/runner-imds.nft"
[[ $(metadata_rules) == "$installed_rules" ]]
for endpoint in 169.254.169.254:8080 '[fd00:ec2::254]:8080'; do
  for uid in 61001 61002 61003; do
    observed=$(in_host runner setpriv --reuid "$uid" --regid "$uid" --clear-groups --no-new-privs \
      curl --disable --silent --fail --noproxy '*' --max-time 2 "http://$endpoint") || observed=denied
    if [[ "$uid" == 61001 ]]; then
      [[ "$observed" == synthetic ]]
    elif [[ "$observed" != denied ]]; then
      printf 'Unexpected metadata access for fixture UID %s.\n' "$uid" >&2
      exit 1
    fi
  done
done
if fetch target 169.254.169.254:8080; then exit 1; fi
printf 'Only the recovery worker could reach either metadata address. Forwarded metadata traffic was refused.\n'
