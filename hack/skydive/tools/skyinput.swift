import Foundation
import CoreAudio

setbuf(stdout, nil)

func addr(_ sel: AudioObjectPropertySelector, _ scope: AudioObjectPropertyScope = kAudioObjectPropertyScopeGlobal) -> AudioObjectPropertyAddress {
    AudioObjectPropertyAddress(mSelector: sel, mScope: scope, mElement: kAudioObjectPropertyElementMain)
}

func defaultInput() -> AudioDeviceID {
    var id = AudioDeviceID(0)
    var size = UInt32(MemoryLayout<AudioDeviceID>.size)
    var a = addr(kAudioHardwarePropertyDefaultInputDevice)
    _ = AudioObjectGetPropertyData(AudioObjectID(kAudioObjectSystemObject), &a, 0, nil, &size, &id)
    return id
}

func deviceName(_ id: AudioDeviceID) -> String {
    var name: CFString = "" as CFString
    var size = UInt32(MemoryLayout<CFString>.size)
    var a = addr(kAudioObjectPropertyName)
    let status = AudioObjectGetPropertyData(id, &a, 0, nil, &size, &name)
    return status == noErr ? (name as String) : ""
}

func hasInput(_ id: AudioDeviceID) -> Bool {
    var a = addr(kAudioDevicePropertyStreamConfiguration, kAudioObjectPropertyScopeInput)
    var size: UInt32 = 0
    guard AudioObjectGetPropertyDataSize(id, &a, 0, nil, &size) == noErr, size > 0 else { return false }
    let buf = UnsafeMutableRawPointer.allocate(byteCount: Int(size), alignment: MemoryLayout<AudioBufferList>.alignment)
    defer { buf.deallocate() }
    guard AudioObjectGetPropertyData(id, &a, 0, nil, &size, buf) == noErr else { return false }
    let abl = UnsafeMutableAudioBufferListPointer(buf.assumingMemoryBound(to: AudioBufferList.self))
    return abl.contains { $0.mNumberChannels > 0 }
}

func allDevices() -> [AudioDeviceID] {
    var a = addr(kAudioHardwarePropertyDevices)
    var size: UInt32 = 0
    guard AudioObjectGetPropertyDataSize(AudioObjectID(kAudioObjectSystemObject), &a, 0, nil, &size) == noErr else { return [] }
    let count = Int(size) / MemoryLayout<AudioDeviceID>.size
    var ids = [AudioDeviceID](repeating: 0, count: count)
    guard AudioObjectGetPropertyData(AudioObjectID(kAudioObjectSystemObject), &a, 0, nil, &size, &ids) == noErr else { return [] }
    return ids
}

func json(_ d: [String: Any]) {
    if let data = try? JSONSerialization.data(withJSONObject: d), let s = String(data: data, encoding: .utf8) { print(s) }
}

let args = CommandLine.arguments
let cmd = args.count > 1 ? args[1].lowercased() : "list"
let cur = defaultInput()
switch cmd {
case "list", "get":
    var list: [[String: Any]] = []
    for id in allDevices() where hasInput(id) {
        list.append(["id": Int(id), "name": deviceName(id), "default": id == cur])
    }
    json(["ok": true, "default": Int(cur), "default_name": deviceName(cur), "inputs": list])
case "set":
    guard args.count > 2 else { json(["ok": false, "error": "missing name"]); exit(1) }
    let needle = args[2].lowercased()
    let matches = allDevices().filter { hasInput($0) && deviceName($0).lowercased().contains(needle) }
    guard let target = matches.first else { json(["ok": false, "error": "no input device matching \(needle)"]); exit(1) }
    var a = addr(kAudioHardwarePropertyDefaultInputDevice)
    var id = target
    let status = AudioObjectSetPropertyData(AudioObjectID(kAudioObjectSystemObject), &a, 0, nil, UInt32(MemoryLayout<AudioDeviceID>.size), &id)
    json(["ok": status == noErr, "status": Int(status), "default": Int(defaultInput()), "default_name": deviceName(defaultInput())])
default:
    json(["ok": false, "error": "usage: skyinput list|get|set <name>"])
}
