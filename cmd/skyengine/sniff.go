package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/pion/webrtc/v4"
)

// startEngineSniffer plays the role of Skydive toward the real transceiver:
// it creates its own offer (audio + video + data channel), posts it to real
// chatgpt.com/realtime/sd with the captured session body/headers, then logs
// every plaintext event that comes back over the data channel.
func startEngineSniffer(ctx context.Context, rawBody []byte, headers http.Header, logf2 func(string, ...any)) {
	pc, err := pionAPI.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		logf2(`{"sniff_pc_error":%q}`, err.Error())
		return
	}
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) { logf2(`{"sniff_pc_state":%q}`, s.String()) })
	pc.OnDataChannel(func(dc *webrtc.DataChannel) { logf2(`{"sniff_incoming_dc":%q}`, dc.Label()) })
	label := "skydive"
	dc, err := pc.CreateDataChannel(label, nil)
	if err != nil {
		logf2(`{"sniff_dc_error":%q}`, err.Error())
		return
	}
	dc.OnOpen(func() { logf2(`{"sniff_dc_open":true}`) })
	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		appendLog("/tmp/sky_sniff.log", fmt.Sprintf("ENGINE_MSG binary=%v len=%d %s", msg.IsString, len(msg.Data), string(msg.Data)))
	})
	// dummy audio + video tracks so the offer mimics the app's m-lines
	if t, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus}, "audio", "sniff"); err == nil {
		_, _ = pc.AddTrack(t)
	}
	if t, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264}, "video", "sniff"); err == nil {
		_, _ = pc.AddTrack(t)
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		logf2(`{"sniff_offer_error":%q}`, err.Error())
		return
	}
	gather := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		logf2(`{"sniff_sld_error":%q}`, err.Error())
		return
	}
	<-gather
	// Rewrite captured request body with our offer SDP
	var bodyMap map[string]any
	if err := json.Unmarshal(rawBody, &bodyMap); err != nil {
		logf2(`{"sniff_body_error":%q}`, err.Error())
		return
	}
	transport, _ := bodyMap["transport"].(map[string]any)
	if transport == nil {
		transport = map[string]any{}
		bodyMap["transport"] = transport
	}
	transport["type"] = "webrtc"
	transport["sdp"] = pc.LocalDescription().SDP
	newBody, _ := json.Marshal(bodyMap)
	// Resolve real IP via DoH and post
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://chatgpt.com/realtime/sd", bytes.NewReader(newBody))
	for k, vs := range headers {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.Header.Del("Content-Length")
	req.ContentLength = int64(len(newBody))
	realIP := resolveRealIP(ctx)
	if realIP == "" {
		logf2(`{"sniff_dns_error":true}`)
		return
	}
	client := newRealClient(realIP)
	resp, err := client.Do(req)
	if err != nil {
		logf2(`{"sniff_post_error":%q}`, err.Error())
		return
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	logf2(`{"sniff_signal_status":%d,"len":%d}`, resp.StatusCode, len(data))
	var answer struct {
		Session struct {
			ID string `json:"id"`
		} `json:"session"`
		Transport struct {
			SDP string `json:"sdp"`
		} `json:"transport"`
	}
	if err := json.Unmarshal(data, &answer); err != nil || answer.Transport.SDP == "" {
		_ = os.WriteFile("/tmp/sky_sniff_signal.json", data, 0o666)
		logf2(`{"sniff_bad_answer":%q}`, string(data[:min(len(data), 300)]))
		return
	}
	_ = os.WriteFile("/tmp/sky_sniff_signal.json", data, 0o666)
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer.Transport.SDP}); err != nil {
		logf2(`{"sniff_srd_error":%q}`, err.Error())
		return
	}
	logf2(`{"sniff_answer_set":true,"session_id":%q}`, answer.Session.ID)
	for i := 0; i < 40; i++ {
		time.Sleep(250 * time.Millisecond)
	}
}
