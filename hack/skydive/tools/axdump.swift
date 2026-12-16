import Cocoa
import ApplicationServices
let pid = pid_t(CommandLine.arguments[1])!
let app = AXUIElementCreateApplication(pid)
AXUIElementSetMessagingTimeout(app, 3)
func attr(_ el: AXUIElement, _ key: String) -> Any? {
    var v: CFTypeRef?
    let r = AXUIElementCopyAttributeValue(el, key as CFString, &v)
    return r == .success ? v : nil
}
func dump(_ el: AXUIElement, _ depth: Int) {
    if depth > 6 { return }
    let role = attr(el, kAXRoleAttribute) as? String ?? ""
    let title = attr(el, kAXTitleAttribute) as? String ?? ""
    let desc = attr(el, kAXDescriptionAttribute) as? String ?? ""
    let value = attr(el, kAXValueAttribute).map { String(describing: $0) } ?? ""
    let ident = attr(el, kAXIdentifierAttribute) as? String ?? ""
    print(String(repeating: "  ", count: depth) + "\(role) t=\(title) d=\(desc) id=\(ident) v=\(value.prefix(60))")
    if let children = attr(el, kAXChildrenAttribute) as? [AXUIElement] {
        for c in children.prefix(60) { dump(c, depth + 1) }
    }
}
if let wins = attr(app, kAXWindowsAttribute) as? [AXUIElement] {
    print("windows:", wins.count)
    for w in wins { print("== WINDOW", attr(w, kAXTitleAttribute) as? String ?? "?"); dump(w, 1) }
}
if let mbAny = attr(app, kAXMenuBarAttribute) { let mb = mbAny as! AXUIElement; if let items = attr(mb, kAXChildrenAttribute) as? [AXUIElement] {
    for item in items { print("MENU:", attr(item, kAXTitleAttribute) as? String ?? "?") }
} }
