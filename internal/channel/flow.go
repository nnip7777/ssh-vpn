package channel

import "hash/fnv"

// HashPacketFlow extracts a stable flow key (L4 proto + addresses) from an
// IPv4/IPv6 packet for flow-pinned channel selection: packets of one flow
// always leave/re-enter on the SAME channel, so they cannot be reordered
// against each other (cross-channel reorder → TCP dup-ACKs → retransmit
// storms). Returns false for non-IP frames (caller falls back to round-robin).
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
		key = append(key, pkt[9])        // protocol
		key = append(key, pkt[12:20]...) // src+dst
	case 6:
		if len(pkt) < 40 {
			return 0, false
		}
		key = append(key, pkt[6])       // next header
		key = append(key, pkt[8:40]...) // src+dst
	default:
		return 0, false
	}
	h := fnv.New32a()
	h.Write(key)
	return h.Sum32(), true
}
