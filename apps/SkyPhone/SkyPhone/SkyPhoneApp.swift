import SwiftUI

@main
struct SkyPhoneApp: App {
    @StateObject private var model = ChatModel()
    var body: some Scene {
        WindowGroup {
            ContentView()
                .environmentObject(model)
                .preferredColorScheme(.dark)
        }
    }
}
