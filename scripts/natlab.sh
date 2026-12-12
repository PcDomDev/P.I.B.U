#!/bin/bash
# NAT test lab: two "home" networks behind NAT routers, a "public internet" between them with a
# STUN server and a mailbox. Needs root, iproute2, iptables, the test binary built with
#   go test -c -o /tmp/lab/core.test ./core
# and the lab server:  (cd scripts/natlab-server && go build -o /tmp/lab/labsrv .)
# usage: natlab.sh <natA> <natB> [extraAdaptersOnA] [MB]       nat = cone | sym | upnp-less variants
set -u
NATA=${1:-cone}; NATB=${2:-cone}; EXTRA=${3:-0}; MB=${4:-24}
BIN=/tmp/lab/core.test; SRV=/tmp/lab/labsrv; DIR=/tmp/lab/run; mkdir -p $DIR; rm -f $DIR/*
cleanup() {
  for n in inet rA rB hA hB; do ip netns pids $n 2>/dev/null | xargs -r kill -9 2>/dev/null; ip netns del $n 2>/dev/null; done
}
cleanup; [ -n "${KEEP:-}" ] || trap cleanup EXIT
for n in inet rA rB hA hB; do ip netns add $n; ip netns exec $n ip link set lo up; ip netns exec $n sysctl -qw net.ipv4.conf.all.rp_filter=0; done
for n in inet rA rB; do ip netns exec $n sysctl -qw net.ipv4.ip_forward=1; done
link() { # name1 ns1 addr1 name2 ns2 addr2
  ip link add $1 type veth peer name $4; ip link set $1 netns $2; ip link set $4 netns $5
  ip netns exec $2 ip addr add $3 dev $1; ip netns exec $5 ip addr add $6 dev $4
  ip netns exec $2 ip link set $1 up; ip netns exec $5 ip link set $4 up
}
link vAw rA 198.51.100.2/24 vAi inet 198.51.100.1/24
link vBw rB 192.0.2.2/24    vBi inet 192.0.2.1/24
link vAl rA 192.168.1.1/24  vAh hA 192.168.1.2/24
link vBl rB 192.168.2.1/24  vBh hB 192.168.2.2/24
ip netns exec rA ip route add default via 198.51.100.1; ip netns exec rB ip route add default via 192.0.2.1
ip netns exec hA ip route add default via 192.168.1.1;  ip netns exec hB ip route add default via 192.168.2.1
ip netns exec inet ip addr add 203.0.113.10/32 dev lo; ip netns exec inet ip addr add 203.0.113.11/32 dev lo; ip netns exec inet ip addr add 203.0.113.12/32 dev lo
for r in A B; do
  nat=$([ $r = A ] && echo $NATA || echo $NATB)
  w=$([ $r = A ] && echo vAw || echo vBw)
  rnd=""; [ "$nat" = sym ] && rnd="--random"
  ip netns exec r$r iptables -t nat -A POSTROUTING -o $w -j MASQUERADE $rnd
  # inbound from the outside is dropped unless it answers something we sent
  ip netns exec r$r iptables -A FORWARD -i $w -m conntrack --ctstate NEW -j DROP
  ip netns exec r$r iptables -A INPUT -i $w -m conntrack --ctstate NEW -j DROP   # like a real router: no answers to the outside
done
# optional line rate on both homes' internet links, e.g.  RATE=100mbit natlab.sh cone cone 0 60
if [ -n "${RATE:-}" ]; then for r in A B; do ip netns exec r$r tc qdisc add dev v${r}w root tbf rate $RATE burst 256kb latency 80ms; done; fi
# extra virtual adapters on A (VPNs, Hyper-V, WSL, docker ...) like a real Windows PC has
for i in $(seq 1 $EXTRA); do ip netns exec hA ip link add x$i type veth peer name y$i; ip netns exec hA ip addr add 172.2$i.0.1/24 dev x$i; ip netns exec hA ip link set x$i up; ip netns exec hA ip link set y$i up; done
ip netns exec inet $SRV 203.0.113.10,203.0.113.11 203.0.113.12:8080 > $DIR/srv.log 2>&1 &
sleep 0.6
[ -n "${NORUN:-}" ] && { echo "lab up"; exit 0; }
export PIBU_STUN=203.0.113.10:3478,203.0.113.11:3478 PIBU_NTFY=http://203.0.113.12:8080 PIBU_LAB_DIR=$DIR PIBU_LAB_MB=$MB
[ -n "${CAP:-}" ] && { ip netns exec inet tcpdump -nn -l -i any udp and not port 3478 > $DIR/cap.txt 2>&1 & sleep 0.5; }
ip netns exec hA env PIBU_LAB=${RA:-send} $BIN -test.run ${TST:-TestLab\$} -test.v -test.timeout 150s > $DIR/send.log 2>&1 &
SP=$!
ip netns exec hB env PIBU_LAB=${RB:-recv} $BIN -test.run ${TST:-TestLab\$} -test.v -test.timeout 150s > $DIR/recv.log 2>&1
for i in $(seq 1 30); do kill -0 $SP 2>/dev/null || break; sleep 0.2; done; kill $SP 2>/dev/null; wait $SP 2>/dev/null
echo "== NAT A=$NATA B=$NATB extra=$EXTRA =="
grep -h 'LAB RESULT' $DIR/send.log $DIR/recv.log || { echo "no result"; tail -5 $DIR/recv.log; }
