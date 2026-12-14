package channel

import "hash/fnv"

// HashPacketFlow extracts a stable 5-tuple flow key (L4 proto + addrs + ports)
// from an IPv4/IPv6 packet for flow-pinned channel selection: packets of one
// TCP/UDP flow always leave/re-enter on the SAME channel, so they cannot be
// reordered against each other (cross-channel reorder → TCP dup-ACKs →
// retransmit storms).
//
// Ports ARE part of the key: speedtest opens many parallel TCP conns between
// the same host pair — without ports they all hash to ONE channel and upload
// collapses to single-channel throughput (~0.4 Mbps observed).
// Returns false for non-IP frames (caller falls back to round-robin).
func HashPacketFlow(pkt []byte) (uint32, bool) {
	if len(pkt) < 1 {
		return 0, false
	}
	var key []byte
	switch pkt[0] >> 4 {
	case 4:
		if len(pkt) < 20 {
			return 0, false
		}
		proto := pkt[9]
		key = append(key, proto)
		key = append(key, pkt[12:20]...) // src+dst IPs
		// TCP/UDP: include ports (5-tuple). Other L4: addresses only.
		if (proto == 6 || proto == 17) && len(pkt) >= 24 {
			key = append(key, pkt[20:24]...) // src+dst ports
		}
	case 6:
		if len(pkt) < 40 {
			return 0, false
		}
		next := pkt[6]
		key = append(key, next)
		key = append(key, pkt[8:40]...) // src+dst addrs
		// TCP/UDP are typically the first next-header; extension headers are
		// rare on our TUN path — only parse ports when offset is safe.
		if (next == 6 || next == 17) && len(pkt) >= 44 {
			key = append(key, pkt[40:44]...) // src+dst ports
		}
	default:
		return 0, false
	}
	h := fnv.New32a()
	h.Write(key)
	return h.Sum32(), true
}
