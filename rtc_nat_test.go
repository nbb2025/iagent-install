package main

import (
	"bytes"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/logging"
	"github.com/pion/transport/v4/vnet"
	"github.com/pion/turn/v4"
	"github.com/pion/webrtc/v4"
)

func requireNATResult(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// All addresses, routers and the STUN listener belong to Pion's in-memory
// network. No host interface or public STUN service participates.
func TestWebRTCBehindTwoNATs(t *testing.T) {
	for _, scenario := range []string{"direct", "udp-blocked"} {
		t.Run(scenario, func(t *testing.T) {
			const stunIP = "192.0.2.53"
			const clientWAN = "192.0.2.10"
			const agentWAN = "192.0.2.20"
			logger := logging.NewDefaultLoggerFactory()
			wan, err := vnet.NewRouter(&vnet.RouterConfig{CIDR: "192.0.2.0/24", LoggerFactory: logger})
			requireNATResult(t, err)
			t.Cleanup(func() { _ = wan.Stop() })
			stunNet, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{stunIP}})
			requireNATResult(t, err)
			requireNATResult(t, wan.AddNet(stunNet))
			var drops atomic.Int64
			if scenario == "udp-blocked" {
				wan.AddChunkFilter(func(c vnet.Chunk) bool {
					src, _, _ := net.SplitHostPort(c.SourceAddr().String())
					dst, _, _ := net.SplitHostPort(c.DestinationAddr().String())
					if (src == clientWAN && dst == agentWAN) || (src == agentWAN && dst == clientWAN) {
						drops.Add(1)
						return false
					}
					return true
				})
			}
			peerBehindNAT := func(cidr, lanIP, wanIP string) *webrtc.PeerConnection {
				router, err := vnet.NewRouter(&vnet.RouterConfig{
					CIDR: cidr, StaticIPs: []string{wanIP}, LoggerFactory: logger,
					NATType: &vnet.NATType{MappingBehavior: vnet.EndpointIndependent, FilteringBehavior: vnet.EndpointAddrPortDependent},
				})
				requireNATResult(t, err)
				host, err := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{lanIP}})
				requireNATResult(t, err)
				requireNATResult(t, router.AddNet(host))
				requireNATResult(t, wan.AddRouter(router))
				var settings webrtc.SettingEngine
				settings.SetNet(host)
				settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
				settings.SetICETimeouts(2*time.Second, 2*time.Second, 200*time.Millisecond)
				pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(settings)).NewPeerConnection(webrtc.Configuration{
					ICEServers: []webrtc.ICEServer{{URLs: []string{"stun:" + stunIP + ":3478"}}},
				})
				requireNATResult(t, err)
				t.Cleanup(func() { _ = pc.Close() })
				return pc
			}
			client := peerBehindNAT("10.51.0.0/24", "10.51.0.42", clientWAN)
			device := peerBehindNAT("10.52.0.0/24", "10.52.0.42", agentWAN)
			requireNATResult(t, wan.Start())
			socket, err := stunNet.ListenPacket("udp4", stunIP+":3478")
			requireNATResult(t, err)
			stun, err := turn.NewServer(turn.ServerConfig{
				LoggerFactory: logger, PacketConnConfigs: []turn.PacketConnConfig{{PacketConn: socket}},
			})
			requireNATResult(t, err)
			t.Cleanup(func() { _ = stun.Close() })

			link := &rtcLink{pc: device, stage: "wan"}
			response := bytes.Repeat([]byte("nat-workspace"), 8000)
			result := make(chan error, 2)
			failed := make(chan struct{}, 1)
			client.OnICEConnectionStateChange(func(state webrtc.ICEConnectionState) {
				if state == webrtc.ICEConnectionStateFailed {
					select {
					case failed <- struct{}{}:
					default:
					}
				}
			})
			device.OnDataChannel(func(dc *webrtc.DataChannel) {
				link.mu.Lock()
				link.dc = dc
				link.mu.Unlock()
				dc.OnMessage(func(m webrtc.DataChannelMessage) {
					if string(m.Data) != "read project" {
						result <- errors.New("incorrect request")
					} else if err := link.send(t.Context(), response); err != nil {
						result <- err
					}
				})
			})
			dc, err := client.CreateDataChannel("workspace", nil)
			requireNATResult(t, err)
			dc.OnOpen(func() {
				if err := dc.Send([]byte("read project")); err != nil {
					result <- err
				}
			})
			var data []byte
			dc.OnMessage(func(m webrtc.DataChannelMessage) {
				if len(m.Data) < 2 || len(m.Data) > fragmentSize+1 || m.Data[0] > 1 {
					result <- errors.New("invalid workspace frame")
					return
				}
				data = append(data, m.Data[1:]...)
				if m.Data[0] == 0 {
					if !bytes.Equal(data, response) {
						result <- errors.New("workspace response differs")
						return
					}
					result <- nil
				}
			})
			exchange := func(from, to *webrtc.PeerConnection, sdp webrtc.SessionDescription, mappedIP string) {
				gathered := webrtc.GatheringCompletePromise(from)
				requireNATResult(t, from.SetLocalDescription(sdp))
				select {
				case <-gathered:
				case <-time.After(5 * time.Second):
					t.Fatal("virtual STUN gather timed out")
				}
				description := from.LocalDescription()
				foundMapping := false
				for _, line := range strings.Split(description.SDP, "\n") {
					fields := strings.Fields(line)
					if len(fields) >= 8 && strings.HasPrefix(fields[0], "a=candidate:") && fields[4] == mappedIP && fields[7] == "srflx" {
						foundMapping = true
						break
					}
				}
				if !foundMapping {
					t.Fatalf("missing STUN mapping for %s", mappedIP)
				}
				requireNATResult(t, to.SetRemoteDescription(*description))
			}
			offer, err := client.CreateOffer(nil)
			requireNATResult(t, err)
			exchange(client, device, offer, clientWAN)
			answer, err := device.CreateAnswer(nil)
			requireNATResult(t, err)
			exchange(device, client, answer, agentWAN)
			select {
			case err := <-result:
				requireNATResult(t, err)
				if scenario != "direct" {
					t.Fatal("blocked data channel opened")
				}
				for pc, wantRemote := range map[*webrtc.PeerConnection]string{client: agentWAN, device: clientWAN} {
					pair, err := pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
					requireNATResult(t, err)
					if pair == nil || pair.Remote.Address != wantRemote {
						t.Fatalf("expected peer mapping %s, got %v", wantRemote, pair)
					}
				}
				if route := link.route(); route != "wan" {
					t.Fatalf("direct path across NAT was classified as %s", route)
				}
				t.Logf("Both selected peer addresses are NAT mappings; received %d bytes over DataChannel", len(response))
			case <-failed:
				if scenario != "udp-blocked" || drops.Load() == 0 {
					t.Fatal("unexpected ICE failure")
				}
				t.Logf("Both STUN mappings exist; dropped %d inter-peer packets and ICE failed", drops.Load())
			case <-time.After(9 * time.Second):
				t.Fatal("missing ICE result")
			}
		})
	}
}
