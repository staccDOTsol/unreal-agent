import AVFoundation
import Foundation

/// Full-duplex voice I/O for SkyPhone.
/// Uses iOS voice-processing I/O (.voiceChat + setVoiceProcessingEnabled) for
/// hardware echo cancellation so the mic stays live while TTS plays; if the
/// user speaks over the reply, playback stops immediately and the interrupting
/// utterance is sent as the next turn.
@MainActor
final class VoiceEngine: NSObject, ObservableObject, AVAudioPlayerDelegate {
    @Published var isListening = false
    @Published var isSpeaking = false
    @Published var level: Float = 0

    var onUtterance: ((Data) -> Void)?

    private let engine = AVAudioEngine()
    private var player: AVAudioPlayer?
    private var tapInstalled = false
    private let stateQueue = DispatchQueue(label: "ai.unreallabs.skyphone.audio")
    private var running = false

    // State touched only on stateQueue.
    private var speakingFlag = false
    private var recording = false
    private var preRoll: [[Float]] = []
    private var chunks: [[Float]] = []
    private var sampleRate: Double = 48000
    private var loudCount = 0
    private var silentCount = 0
    private var frameCount = 0
    private var lastLevelDispatch = Date.distantPast

    func start() throws {
        if running && engine.isRunning { return }
        let session = AVAudioSession.sharedInstance()
        // .mixWithOthers keeps the audio session alive alongside other apps,
        // and UIBackgroundModes=audio keeps mic+TTS running when backgrounded.
        try session.setCategory(.playAndRecord, mode: .voiceChat, options: [.defaultToSpeaker, .allowBluetooth, .mixWithOthers])
        try session.setActive(true)
        installObservers()
        let input = engine.inputNode
        #if targetEnvironment(simulator)
        // Simulator VoiceProcessingIO deadlocks on audio session init; run
        // plain I/O there. Physical iPhones enable hardware AEC below.
        #else
        try? input.setVoiceProcessingEnabled(true)
        #endif
        let fmt = input.outputFormat(forBus: 0)
        sampleRate = fmt.sampleRate > 0 ? fmt.sampleRate : 48000
        if tapInstalled { input.removeTap(onBus: 0) }
        input.installTap(onBus: 0, bufferSize: 1024, format: fmt) { [weak self] buf, _ in
            self?.process(buf: buf)
        }
        tapInstalled = true
        engine.prepare()
        try engine.start()
        running = true
        isListening = true
    }

    private func installObservers() {
        let nc = NotificationCenter.default
        nc.removeObserver(self, name: AVAudioSession.interruptionNotification, object: nil)
        nc.removeObserver(self, name: AVAudioSession.routeChangeNotification, object: nil)
        nc.removeObserver(self, name: AVAudioSession.mediaServicesWereResetNotification, object: nil)
        nc.addObserver(self, selector: #selector(handleInterruption(_:)), name: AVAudioSession.interruptionNotification, object: nil)
        nc.addObserver(self, selector: #selector(handleRouteChange(_:)), name: AVAudioSession.routeChangeNotification, object: nil)
        nc.addObserver(self, selector: #selector(handleMediaReset(_:)), name: AVAudioSession.mediaServicesWereResetNotification, object: nil)
    }

    @objc private func handleInterruption(_ note: Notification) {
        guard let raw = note.userInfo?[AVAudioSessionInterruptionTypeKey] as? UInt,
              let type = AVAudioSession.InterruptionType(rawValue: raw) else { return }
        if type == .ended {
            Task { @MainActor [weak self] in
                guard let self else { return }
                self.running = false
                try? self.start()
            }
        }
    }

    @objc private func handleRouteChange(_ note: Notification) {
        guard let raw = note.userInfo?[AVAudioSessionRouteChangeReasonKey] as? UInt,
              let reason = AVAudioSession.RouteChangeReason(rawValue: raw) else { return }
        if reason == .oldDeviceUnavailable || reason == .newDeviceAvailable {
            Task { @MainActor [weak self] in
                guard let self, self.running else { return }
                self.isSpeaking = false
                self.stateQueue.async { self.speakingFlag = false }
            }
        }
    }

    @objc private func handleMediaReset(_ note: Notification) {
        Task { @MainActor [weak self] in
            guard let self, self.running else { return }
            self.running = false
            try? self.start()
        }
    }

    func stop() {
        if tapInstalled {
            engine.inputNode.removeTap(onBus: 0)
            tapInstalled = false
        }
        engine.stop()
        running = false
        isListening = false
        stopSpeaking()
    }

    func play(wav data: Data) {
        stopSpeaking()
        do {
            let p = try AVAudioPlayer(data: data)
            p.delegate = self
            p.prepareToPlay()
            player = p
            isSpeaking = true
            stateQueue.async { self.speakingFlag = true }
            p.play()
        } catch {
            isSpeaking = false
        }
    }

    func stopSpeaking() {
        player?.stop()
        player = nil
        isSpeaking = false
        stateQueue.async { self.speakingFlag = false }
    }

    nonisolated func audioPlayerDidFinishPlaying(_ player: AVAudioPlayer, successfully flag: Bool) {
        Task { @MainActor [weak self] in
            self?.player = nil
            self?.isSpeaking = false
            self?.stateQueue.async { self?.speakingFlag = false }
        }
    }

    private func process(buf: AVAudioPCMBuffer) {
        let n = Int(buf.frameLength)
        guard n > 0, let ch = buf.floatChannelData?[0] else { return }
        var samples = [Float](repeating: 0, count: n)
        var sum: Float = 0
        for i in 0..<n {
            let v = ch[i]
            samples[i] = v
            sum += v * v
        }
        let rms = sqrt(sum / Float(n))

        // Keep the UI meter cheap (<=10 Hz).
        let now = Date()
        if now.timeIntervalSince(lastLevelDispatch) > 0.1 {
            lastLevelDispatch = now
            let lvl = min(1, rms * 12)
            DispatchQueue.main.async { [weak self] in self?.level = lvl }
        }

        let sr = sampleRate
        stateQueue.async { [weak self] in
            guard let self else { return }
            let speaking = self.speakingFlag
            let speakThreshold: Float = speaking ? 0.055 : 0.022
            let silenceThreshold: Float = 0.014

            if !self.recording {
                self.preRoll.append(samples)
                if self.preRoll.count > 10 { self.preRoll.removeFirst() }
                if rms > speakThreshold {
                    self.loudCount += 1
                } else {
                    self.loudCount = 0
                }
                let needed = speaking ? 4 : 3
                if self.loudCount >= needed {
                    // Barge-in: stop the Mac's reply immediately and record this utterance.
                    if speaking {
                        DispatchQueue.main.async { [weak self] in self?.stopSpeaking() }
                    }
                    self.recording = true
                    self.speakingFlag = false
                    self.chunks = self.preRoll
                    self.preRoll.removeAll()
                    self.loudCount = 0
                    self.silentCount = 0
                    self.frameCount = self.chunks.reduce(0) { $0 + $1.count }
                }
                return
            }

            self.chunks.append(samples)
            self.frameCount += n
            if rms < silenceThreshold {
                self.silentCount += 1
            } else {
                self.silentCount = 0
            }
            let minFrames = Int(sr * 0.35)
            let maxFrames = Int(sr * 15.0)
            let silenceLimit = Int(Double(sr) / Double(n) * 0.40)
            if (self.silentCount >= max(8, silenceLimit) && self.frameCount >= minFrames) || self.frameCount >= maxFrames {
                let all = self.chunks
                let total = self.frameCount
                self.chunks = []
                self.recording = false
                self.silentCount = 0
                self.frameCount = 0
                let srNow = sr
                guard total >= minFrames else { return }
                let wav = VoiceEngine.encodeWAV(chunks: all, sampleRate: srNow)
                DispatchQueue.main.async { [weak self] in
                    self?.onUtterance?(wav)
                }
            }
        }
    }

    nonisolated private static func encodeWAV(chunks: [[Float]], sampleRate: Double) -> Data {
        let total = chunks.reduce(0) { $0 + $1.count }
        guard total > 0 else { return Data() }
        var flat = [Float]()
        flat.reserveCapacity(total)
        for c in chunks { flat.append(contentsOf: c) }
        let target: Double = 16000
        let ratio = sampleRate / target
        let outCount = max(1, Int(Double(total) / ratio))
        var pcm = [Int16](repeating: 0, count: outCount)
        for i in 0..<outCount {
            let start = Int(Double(i) * ratio)
            let end = min(total, max(start + 1, Int(Double(i + 1) * ratio)))
            var s: Float = 0
            for j in start..<end { s += flat[j] }
            s /= Float(max(1, end - start))
            s = max(-1, min(1, s))
            pcm[i] = Int16(s * 32767.0)
        }
        var data = Data()
        let dataBytes = outCount * 2
        let riffSize = UInt32(36 + dataBytes)
        data.append(contentsOf: Array("RIFF".utf8))
        data.append(contentsOf: withUnsafeBytes(of: riffSize.littleEndian) { Array($0) })
        data.append(contentsOf: Array("WAVEfmt ".utf8))
        data.append(contentsOf: withUnsafeBytes(of: UInt32(16).littleEndian) { Array($0) })
        data.append(contentsOf: withUnsafeBytes(of: UInt16(1).littleEndian) { Array($0) })
        data.append(contentsOf: withUnsafeBytes(of: UInt16(1).littleEndian) { Array($0) })
        data.append(contentsOf: withUnsafeBytes(of: UInt32(16000).littleEndian) { Array($0) })
        data.append(contentsOf: withUnsafeBytes(of: UInt32(32000).littleEndian) { Array($0) })
        data.append(contentsOf: withUnsafeBytes(of: UInt16(2).littleEndian) { Array($0) })
        data.append(contentsOf: withUnsafeBytes(of: UInt16(16).littleEndian) { Array($0) })
        data.append(contentsOf: Array("data".utf8))
        data.append(contentsOf: withUnsafeBytes(of: UInt32(dataBytes).littleEndian) { Array($0) })
        pcm.withUnsafeBufferPointer { data.append(UnsafeBufferPointer(start: UnsafeRawPointer($0.baseAddress!).assumingMemoryBound(to: UInt8.self), count: dataBytes)) }
        return data
    }
}
