import Foundation
import Vision
import AppKit
import CoreGraphics

let path = CommandLine.arguments.count > 1 ? CommandLine.arguments[1] : "/tmp/sky_cu.png"
guard let img = NSImage(contentsOfFile: path), let cg = img.cgImage(forProposedRect: nil, context: nil, hints: nil) else {
    print("[]"); exit(1)
}
let W = Double(cg.width), H = Double(cg.height)
var items: [[String: Any]] = []
let req = VNRecognizeTextRequest()
req.recognitionLevel = .accurate
req.usesLanguageCorrection = true
req.recognitionLanguages = ["en-US"]
req.minimumTextHeight = 0.005
let handler = VNImageRequestHandler(cgImage: cg, options: [:])
try? handler.perform([req])
for obs in (req.results ?? []) {
    guard let top = obs.topCandidates(1).first else { continue }
    let b = obs.boundingBox // normalized, origin bottom-left
    let cx = Double(b.origin.x + b.width / 2)
    let cy = 1.0 - Double(b.origin.y + b.height / 2)
    items.append(["text": top.string, "nx": cx, "ny": cy, "w": Double(b.width), "h": Double(b.height)])
}
var out: [String: Any] = ["w": W, "h": H, "items": items]
// frontmost app + on-screen window titles
if let app = NSWorkspace.shared.frontmostApplication { out["app"] = app.localizedName ?? "" }
if let list = CGWindowListCopyWindowInfo([.optionOnScreenOnly, .excludeDesktopElements], kCGNullWindowID) as? [[String: Any]] {
    var titles: [String] = []
    for w in list {
        if let layer = w[kCGWindowLayer as String] as? Int, layer == 0, let owner = w[kCGWindowOwnerName as String] as? String {
            let name = w[kCGWindowName as String] as? String ?? ""
            let t = name.isEmpty ? owner : owner + ": " + name
            if !titles.contains(t) { titles.append(t) }
        }
    }
    out["windows"] = Array(titles.prefix(12))
}
let data = try! JSONSerialization.data(withJSONObject: out)
print(String(data: data, encoding: .utf8)!)
