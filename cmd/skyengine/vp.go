package main

import (
	"encoding/binary"
	"math"
	"net"
	"sync"
	"time"
)

// VoiceProcessingIO barge-in listener. The user LaunchAgent `skyvp` (Mac1)
// streams AEC-processed 16 kHz mono Int16 mic audio to 127.0.0.1:8798.
// While TTS is playing, the engine watches this stream for speech that rises
// above the echo-reduced floor: on detection it kills playback immediately
// and transcribes the interrupting utterance from the same stream.

const (
	vpSampleRate  = 16000
	vpListenAddr  = "127.0.0.1:8798"
	vpRingSeconds = 8
	vpFrameLen    = 320 // 20ms
)

var (
	vpMu         sync.Mutex
	vpAmbient    float64 = 0.0007
	vpEchoEMA    float64 = 0.0015
	vpRecording  bool
	vpRec        []int16
	vpPreRoll    []int16
	vpLoud       int
	vpSilent     int
	vpLastRMSLog time.Time
	vpConnected  bool
	vpActiveConn net.Conn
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

func startVPIOListener() {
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
		vpRemainder = nil
		vpRecording = false
		vpRec = nil
		vpLoud = 0
		vpMu.Unlock()
		go vpHandleConn(conn)
	}
}

func vpHandleConn(conn net.Conn) {
	defer conn.Close()
	vpMu.Lock()
	vpConnected = true
	vpRecording = false
	vpRec = nil
	vpPreRoll = nil
	vpH := 0.0
	vpMu.Unlock()
	logf(`{"vp_connected":true,"remote":%q}`, conn.RemoteAddr().String())
	buf := make([]byte, 4096)
	var carry []byte
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			data := append(carry, buf[:n]...)
			usable := len(data) &^ 1
			carry = append([]byte(nil), data[usable:]...)
			samples := make([]int16, usable/2)
			for i := 0; i < len(samples); i++ {
				samples[i] = int16(binary.LittleEndian.Uint16(data[i*2:]))
			}
			vpH = vpProcessSamples(samples, vpH)
		}
		if err != nil {
			break
		}
	}
	vpMu.Lock()
	if vpActiveConn == conn {
		vpConnected = false
		vpActiveConn = nil
	}
	vpMu.Unlock()
	logf(`{"vp_disconnected":true,"remote":%q}`, conn.RemoteAddr().String())
}

// vpProcessSamples consumes stream samples in 20ms frames; returns remainder
// (we keep processing whole frames via a package-local remainder slice).
var vpRemainder []int16

func vpProcessSamples(samples []int16, _ float64) float64 {
	full := append(vpRemainder, samples...)
	nFrames := len(full) / vpFrameLen
	for f := 0; f < nFrames; f++ {
		frame := full[f*vpFrameLen : (f+1)*vpFrameLen]
		vpHandleFrame(frame)
	}
	vpRemainder = append([]int16(nil), full[nFrames*vpFrameLen:]...)
	return 0
}

func vpHandleFrame(frame []int16) {
	rms := vpRMSFloat(frame)
	now := time.Now()
	micMu.Lock()
	inTTS := ttsBusy || now.Before(ttsUntil)
	busy := micBusy || now.Before(micCooldown)
	micMu.Unlock()

	vpMu.Lock()
	defer vpMu.Unlock()
	if !inTTS && !vpRecording {
		// Slow ambient floor estimator when nothing is playing.
		vpAmbient = 0.96*vpAmbient + 0.04*rms
		// Keep a small pre-roll ring for when playback starts.
		vpPreRoll = append(vpPreRoll, frame...)
		maxPre := vpSampleRate * 2
		if len(vpPreRoll) > maxPre {
			vpPreRoll = vpPreRoll[len(vpPreRoll)-maxPre:]
		}
		return
	}
	if busy && !vpRecording {
		return
	}
	// Threshold: adaptive to the ambient floor, minimum loud enough to clear
	// VoiceProcessingIO residual speaker echo.
	// Learn the VoiceProcessingIO residual echo during TTS so the trigger
	// adapts to loudness/room without false-firing on the reply itself.
	if !vpRecording {
		vpEchoEMA = 0.85*vpEchoEMA + 0.15*rms
		if now.Sub(vpLastRMSLog) > 800*time.Millisecond {
			vpLastRMSLog = now
			logf(`{"vp_tts_level":true,"rms":%.4f,"ambient":%.4f,"echo_ema":%.4f}`, rms, vpAmbient, vpEchoEMA)
		}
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
	if !vpRecording {
		if rms > thr {
			vpLoud++
		} else {
			vpLoud = 0
		}
		if vpLoud >= 3 {
			// Speech detected during TTS: kill playback now and capture.
			interruptTTS()
			vpRecording = true
			preStart := len(vpPreRoll) - vpSampleRate*350/1000
			if preStart < 0 {
				preStart = 0
			}
			vpRec = append([]int16(nil), vpPreRoll[preStart:]...)
			vpRec = append(vpRec, frame...)
			vpLoud = 0
			vpSilent = 0
			logf(`{"barge_vp_detect":true,"rms":%.4f,"ambient":%.4f,"thr":%.4f}`, rms, vpAmbient, thr)
		}
		return
	}
	vpRec = append(vpRec, frame...)
	if rms < 0.0012 {
		vpSilent++
	} else {
		vpSilent = 0
	}
	maxLen := vpSampleRate * 12
	shouldFinish := (vpSilent >= 18 && len(vpRec) >= vpSampleRate*350/1000) || len(vpRec) >= maxLen
	if !shouldFinish {
		if now.Sub(vpLastRMSLog) > 2*time.Second {
			vpLastRMSLog = now
			logf(`{"vp_barge_level":true,"rms":%.4f,"thr":%.4f,"rec_ms":%d}`, rms, thr, len(vpRec)*1000/vpSampleRate)
		}
		return
	}
	rec := append([]int16(nil), vpRec...)
	vpRecording = false
	vpRec = nil
	vpSilent = 0
	durMs := int64(len(rec) * 1000 / vpSampleRate)
	rawRms := int(vpRMSFloat(rec) * 32768)
	wav := vpEncodeWAV(rec)
	logf(`{"barge_vp_finalize":true,"samples":%d,"ms":%d,"rms":%d}`, len(rec), durMs, rawRms)
	go handleUtteranceWav(wav, durMs, false, rawRms, 0)
}
