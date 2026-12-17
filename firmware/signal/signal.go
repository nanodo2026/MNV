package signal

import (
	"github.com/pion/webrtc/v3"
)

func DefaultOptions() *ConnectionOptions {
	return &ConnectionOptions{
		ICEServers: []webrtc.ICEServer{
			{URLs: []string{"stun:stun.l.google.com:19302"}},
		},
		ClientID:     getULID(),
		UseTrickeICE: true,
	}
}

func NewConnection(signalingURL string, roomID string, options *ConnectionOptions, debug bool, isRelay bool) *Connection {
	transportPolicy := webrtc.ICETransportPolicyAll
	if isRelay {
		transportPolicy = webrtc.ICETransportPolicyRelay
	}

	if options == nil {
		options = DefaultOptions()
	}

	c := &Connection{
		SignalingURL:  signalingURL,
		RoomID:        roomID,
		Options:       options,
		Debug:         debug,
		AuthnMetadata: nil,

		authzMetadata:   nil,
		connectionState: webrtc.ICEConnectionStateNew,
		connectionID:    "",
		ws:              nil,
		pc:              nil,
		pcConfig: webrtc.Configuration{
			ICEServers:         options.ICEServers,
			ICETransportPolicy: transportPolicy,
		},
		isOffer:       false,
		isExistClient: false,

		dataChannels: map[string]*webrtc.DataChannel{},

		onOpenHandler:    func(metadata *interface{}) {},
		onConnectHandler: func(videoTrack, audioTrack *webrtc.TrackLocalStaticSample) {},
		// onConnectHandler:     func(videoTrack,audioTrack *webrtc.TrackLocalStaticRTP) {},
		onDisconnectHandler:  func(reason string, err error) {},
		onTrackPacketHandler: func(track *webrtc.TrackRemote) {},
		onByeHandler:         func() {},
		onDataChannelHandler: func(dc *webrtc.DataChannel) {},
	}

	return c
}
