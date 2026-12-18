import Foundation
import AVFoundation
import Network
setbuf(stdout, nil)

// skyvp: always-on VoiceProcessingIO microphone bridge for Mac1 speaker
// barge-in. Apple's voice-processing input node cancels speaker/TTS echo from
// the mic; we stream 16 kHz mono Int16 PCM to skyengine on 127.0.0.1:8798.

let host = "127.0.0.1"
let port = 8798
let engine = AVAudioEngine()
let input = engine.inputNode
do {
    try input.setVoiceProcessingEnabled(true)
} catch {
    print("skyvp: voice processing error \(error)")
}
let fmt = input.outputFormat(forBus: 0)
let srcRate = fmt.sampleRate > 0 ? fmt.sampleRate : 48000
let ratio = srcRate / 16000.0
var conn: NWConnection?
var pending = [Float]()
var sendBuf = Data()
let q = DispatchQueue(label: "skyvp.net")

func connect() {
    let c = NWConnection(host: NWEndpoint.Host(host), port: NWEndpoint.Port(rawValue: UInt16(port))!, using: .tcp)
    c.stateUpdateHandler = { st in
        switch st {
        case .ready:
            // print("skyvp connected")
            break
        case .failed, .waiting, .cancelled:
            c.cancel()
            q.asyncAfter(deadline: .now() + 1.0) {
                if conn === c { connect() }
            }
        default: break
        }
    }
    c.start(queue: q)
    conn = c
}
connect()

func pushSamples(_ samples: [Float]) {
    pending.append(contentsOf: samples)
    let outCount = Int(Double(pending.count) / ratio)
    if outCount <= 0 { return }
    var pcm = [Int16](repeating: 0, count: outCount)
    for i in 0..<outCount {
        let a = Int(Double(i) * ratio)
        let b = min(pending.count, max(a + 1, Int(Double(i + 1) * ratio)))
        var s: Float = 0
        for j in a..<b { s += pending[j] }
        s /= Float(max(1, b - a))
        s = max(-1, min(1, s))
        pcm[i] = Int16(s * 32767.0)
    }
    let drop = min(pending.count, Int(Double(outCount) * ratio))
    if drop > 0 { pending.removeFirst(drop) }
    pcm.withUnsafeBytes { raw in
        sendBuf.append(contentsOf: raw)
    }
    if sendBuf.count >= 640, let c = conn {
        let chunk = sendBuf
        sendBuf = Data()
        c.send(content: chunk, completion: .contentProcessed { err in
            if err != nil { c.cancel() }
        })
    }
}

input.installTap(onBus: 0, bufferSize: 1024, format: nil) { buf, _ in
    let n = Int(buf.frameLength)
    guard n > 0, let ch = buf.floatChannelData?[0] else { return }
    var mono = [Float](repeating: 0, count: n)
    for i in 0..<n { mono[i] = ch[i] }
    q.async { pushSamples(mono) }
}

while true {
    do {
        try engine.start()
        print("skyvp running rate=\(srcRate) channels=\(fmt.channelCount)")
        break
    } catch {
        print("skyvp start error \(error); retrying")
        sleep(2)
    }
}
RunLoop.current.run()
