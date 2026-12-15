package congestion

import (
	"github.com/apernet/quic-go"
	"github.com/apernet/quic-go/congestion"

	"github.com/david88558855/frp-package/pkg/congestion/bbr"
)

// UseBBR replaces the connection's congestion controller with BBR.
//
// The controller must be seeded with the datagram size QUIC itself starts at,
// never with a larger value: the first path MTU probe can land between the two,
// which QUIC reports as an increase but the controller can only see as a
// decrease. The address-based guess stays a floor for paths we can't reason
// about, so take the smaller of the two.
func UseBBR(conn *quic.Conn) {
	conn.SetCongestionControl(bbr.NewBbrSender(
		bbr.DefaultClock{},
		seedPacketSize(conn.InitialPacketSize(), bbr.GetInitialPacketSize(conn.RemoteAddr())),
		bbr.ProfileStandard,
	))
}

func seedPacketSize(quicSize, byAddr congestion.ByteCount) congestion.ByteCount {
	if quicSize <= 0 {
		return byAddr
	}
	return min(quicSize, byAddr)
}
