package signal

import "github.com/pion/webrtc/v3"

type ConnectionOptions struct {
	ClientID string

	ICEServers []webrtc.ICEServer

	SignalingKey string

	UseTrickeICE bool
}
