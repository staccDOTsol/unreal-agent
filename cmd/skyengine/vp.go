package main

import (
	"encoding/binary"
	"math"
	"net"
	"sync"
	"time"
)

// VoiceProcessingIO microphone bridge + barge-in.
// The user LaunchAgent `skyvp` streams AEC-processed 16 kHz mono Int16 mic
// audio to 127.0.0.1:8798. When connected it is the primary microphone for
// normal speech AND for barge-in during TTS; if it disconnects, the app's
// Opus mic stream takes over again.

const (
	vpSampleRate    = 16000
	vpListenAddr    = "127.0.0.1:8798"
	vpFrameLen      = 320 // 20ms
	vpPreRollMax    = vpSampleRate * 2
	vpMaxRecSec     = 12
	vpSilenceFrames = 22 // ~440ms
)

type vpRecMode int

const (
	vpIdle vpRecMode = iota
	vpNormal
	vpBarge
)

type vpWavItem struct {
	wav       []byte
	durMs     int64
	rawRms    int
	fromBarge bool
}

var (
	vpMu           sync.Mutex
	vpActiveConn   net.Conn
	vpAmbient      float64 = 0.0014
	vpEchoEMA      float64 = 0.0015
	vpMode         vpRecMode
	vpRec          []int16
	vpPreRoll      []int16
	vpLoud         int
	vpSilent       int
	vpConnected    bool
	vpLastLog      time.Time
	vpDispatchCh   = make(chan vpWavItem, 6)
	vpDispatchOnce sync.Once
)

func vpEncodeWAV(samples []int16) []byte {
	dataBytes := len(samples) * 2
	out := make([]byte, 44+dataBytes)
	copy(out[0:4], "RIFF")
	binary.LittleEndian.PutUint32(out[4:8], uint32(36+dataBytes))
	copy(out[8:12], "WAVE")
	copy(out[12:16], "fmt ")
	binary.LittleEndian.PutUint32(out[16:20], 16)
	binary.LittleEndian.PutUint16(out[20:22], 1)
	binary.LittleEndian.PutUint16(out[22:24], 1)
	binary.LittleEndian.PutUint32(out[24:28], vpSampleRate)
	binary.LittleEndian.PutUint32(out[28:32], vpSampleRate*2)
	binary.LittleEndian.PutUint16(out[32:34], 2)
	binary.LittleEndian.PutUint16(out[34:36], 16)
	copy(out[36:40], "data")
	binary.LittleEndian.PutUint32(out[40:44], uint32(dataBytes))
	for i, s := range samples {
		binary.LittleEndian.PutUint16(out[44+i*2:], uint16(s))
	}
	return out
}

func vpRMSFloat(samples []int16) float64 {
	if len(samples) == 0 {
		return 0
	}
	var sum float64
	for _, s := range samples {
		v := float64(s) / 32768.0
		sum += v * v
	}
	return math.Sqrt(sum / float64(len(samples)))
}

func vpConnectedActive() bool {
	vpMu.Lock()
	defer vpMu.Unlock()
	return vpConnected && vpActiveConn != nil
}

func startVPIOListener() {
	vpDispatchOnce.Do(func() {
		go vpDispatchLoop()
	})
	ln, err := net.Listen("tcp", vpListenAddr)
	if err != nil {
		logf(`{"vp_listen_error":%q}`, err.Error())
		return
	}
	logf(`{"vp_listen":%q}`, vpListenAddr)
	for {
		conn, err := ln.Accept()
		if err != nil {
			time.Sleep(200 * time.Millisecond)
			continue
		}
		vpMu.Lock()
		if vpActiveConn != nil {
			_ = vpActiveConn.Close()
		}
		vpActiveConn = conn
		vpMode = vpIdle
		vpRec = nil
		vpPreRoll = nil
		vpLoud = 0
		vpSilent = 0
		vpMu.Unlock()
		go vpHandleConn(conn)
	}
}

func vpHandleConn(conn net.Conn) {
	defer conn.Close()
	vpMu.Lock()
	vpConnected = true
	vpMu.Unlock()
	logf(`{"vp_connected":true,"remote":%q}`, conn.RemoteAddr().String())
	vpConnLoop(conn)
}

func byteToSamples(b []byte) []int16 {
	out := make([]int16, len(b)/2)
	for i := range out {
		out[i] = int16(binary.LittleEndian.Uint16(b[i*2:]))
	}
	return out
}

func vpConnLoop(conn net.Conn) {
	defer func() {
		vpMu.Lock()
		if vpActiveConn == conn {
			vpConnected = false
			vpActiveConn = nil
			vpMode = vpIdle
			vpRec = nil
		}
		vpMu.Unlock()
		logf(`{"vp_disconnected":true,"remote":%q}`, conn.RemoteAddr().String())
	}()
	buf := make([]byte, 4096)
	var carry []byte
	frameBytes := vpFrameLen * 2
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			carry = append(carry, buf[:n]...)
			for len(carry) >= frameBytes {
				samples := byteToSamples(carry[:frameBytes])
				carry = append([]byte(nil), carry[frameBytes:]...)
				vpHandleFrame(samples)
			}
		}
		if err != nil {
			return
		}
	}
}

func vpDispatchLoop() {
	for item := range vpDispatchCh {
		if !localListenEnabled.Load() {
			continue
		}
		timeout := time.Now().Add(25 * time.Second)
		for time.Now().Before(timeout) {
			micMu.Lock()
			busy := micBusy || time.Now().Before(micCooldown)
			inTTS := (ttsBusy || time.Now().Before(ttsUntil)) && !item.fromBarge
			micMu.Unlock()
			if !busy && !inTTS {
				break
			}
			time.Sleep(80 * time.Millisecond)
		}
		logf(`{"vp_dispatch":true,"ms":%d,"barge":%v}`, item.durMs, item.fromBarge)
		handleUtteranceWav(item.wav, item.durMs, false, item.rawRms, 0)
	}
}

func vpQueueWav(rec []int16, fromBarge bool) {
	cp := append([]int16(nil), rec...)
	durMs := int64(len(cp) * 1000 / vpSampleRate)
	rawRms := int(vpRMSFloat(cp) * 32768)
	wav := vpEncodeWAV(cp)
	select {
	case vpDispatchCh <- vpWavItem{wav: wav, durMs: durMs, rawRms: rawRms, fromBarge: fromBarge}:
	default:
		// Drop oldest to keep the newest interrupting/follow-up utterance.
		select {
		case <-vpDispatchCh:
		default:
		}
		select {
		case vpDispatchCh <- vpWavItem{wav: wav, durMs: durMs, rawRms: rawRms, fromBarge: fromBarge}:
		default:
		}
	}
	logf(`{"vp_finalize":true,"ms":%d,"rms":%d,"barge":%v}`, durMs, rawRms, fromBarge)
}

func vpStartRecLocked(mode vpRecMode, includePreRoll bool) {
	vpMode = mode
	if includePreRoll {
		preStart := len(vpPreRoll) - vpSampleRate*400/1000
		if preStart < 0 {
			preStart = 0
		}
		vpRec = append([]int16(nil), vpPreRoll[preStart:]...)
	} else {
		vpRec = nil
	}
	vpPreRoll = nil
	vpLoud = 0
	vpSilent = 0
}

func vpHandleFrame(frame []int16) {
	if !localListenEnabled.Load() {
		return
	}
	rms := vpRMSFloat(frame)
	now := time.Now()
	micMu.Lock()
	inTTS := ttsBusy || now.Before(ttsUntil)
	busy := micBusy || now.Before(micCooldown)
	micMu.Unlock()

	vpMu.Lock()
	defer vpMu.Unlock()

	// Already recording an utterance? Continue until silence regardless of TTS
	// state (a barge kills TTS while the user is still talking).
	if vpMode != vpIdle {
		vpRec = append(vpRec, frame...)
		silenceThr := 0.0012
		if a := vpAmbient * 1.1; a > silenceThr {
			silenceThr = a
		}
		if rms < silenceThr {
			vpSilent++
		} else {
			vpSilent = 0
		}
		maxLen := vpSampleRate * vpMaxRecSec
		shouldFinish := (vpSilent >= vpSilenceFrames && len(vpRec) >= vpSampleRate*350/1000) || len(vpRec) >= maxLen
		if shouldFinish {
			mode := vpMode
			rec := append([]int16(nil), vpRec...)
			vpMode = vpIdle
			vpRec = nil
			vpSilent = 0
			go vpQueueWav(rec, mode == vpBarge)
		} else if now.Sub(vpLastLog) > 1500*time.Millisecond {
			vpLastLog = now
			logf(`{"vp_rec_level":true,"mode":%d,"rms":%.4f,"rec_ms":%d}`, int(vpMode), rms, len(vpRec)*1000/vpSampleRate)
		}
		return
	}

	if inTTS {
		// Learn VoiceProcessingIO residual echo during TTS.
		vpEchoEMA = 0.85*vpEchoEMA + 0.15*rms
		if now.Sub(vpLastLog) > 800*time.Millisecond {
			vpLastLog = now
			logf(`{"vp_tts_level":true,"rms":%.4f,"ambient":%.4f,"echo_ema":%.4f}`, rms, vpAmbient, vpEchoEMA)
		}
		if busy {
			return
		}
		thr := 0.0035
		if a := vpAmbient*4.0 + 0.0015; a > thr {
			thr = a
		}
		if e := vpEchoEMA*2.8 + 0.0020; e > thr {
			thr = e
		}
		if thr > 0.03 {
			thr = 0.03
		}
		if rms > thr {
			vpLoud++
		} else {
			vpLoud = 0
		}
		if vpLoud >= 3 {
			interruptTTS()
			vpStartRecLocked(vpBarge, true)
			vpRec = append(vpRec, frame...)
			logf(`{"barge_vp_detect":true,"rms":%.4f,"ambient":%.4f,"echo_ema":%.4f,"thr":%.4f}`, rms, vpAmbient, vpEchoEMA, thr)
		}
		return
	}

	// Idle: slow ambient estimator + normal speech VAD.
	vpAmbient = 0.96*vpAmbient + 0.04*rms
	vpPreRoll = append(vpPreRoll, frame...)
	if len(vpPreRoll) > vpPreRollMax {
		vpPreRoll = vpPreRoll[len(vpPreRoll)-vpPreRollMax:]
	}
	thr := 0.0030
	if a := vpAmbient*2.6 + 0.0010; a > thr {
		thr = a
	}
	if thr > 0.012 {
		thr = 0.012
	}
	if rms > thr {
		vpLoud++
	} else {
		vpLoud = 0
	}
	if vpLoud >= 3 && !busy {
		vpStartRecLocked(vpNormal, true)
		vpRec = append(vpRec, frame...)
		logf(`{"vp_vad_start":true,"rms":%.4f,"ambient":%.4f,"thr":%.4f}`, rms, vpAmbient, thr)
	}
}
