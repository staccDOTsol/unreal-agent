import SwiftUI

struct ContentView: View {
    @EnvironmentObject var model: ChatModel
    @State private var draft = ""
    @FocusState private var inputFocused: Bool

    var body: some View {
        ZStack {
            Color(red: 0.03, green: 0.04, blue: 0.06).ignoresSafeArea()
            VStack(spacing: 0) {
                header
                Divider().overlay(Color.white.opacity(0.08))
                transcript
                composer
            }
        }
        .task { model.start() }
        .sheet(isPresented: $model.showSettings) {
            SettingsView(url: model.baseURL, token: model.token) { url, token in
                model.applySettings(url: url, token: token)
                model.showSettings = false
            }
        }
        .sheet(isPresented: $model.showTasks) {
            TasksView()
                .environmentObject(model)
                .preferredColorScheme(.dark)
        }
    }

    private var header: some View {
        HStack(spacing: 10) {
            Circle()
                .fill(model.connected ? Color.green : Color.red)
                .frame(width: 9, height: 9)
                .shadow(color: (model.connected ? Color.green : Color.red).opacity(0.8), radius: 5)
            VStack(alignment: .leading, spacing: 2) {
                Text("SkyPhone")
                    .font(.system(size: 17, weight: .heavy, design: .rounded))
                    .foregroundStyle(.white)
                Text(model.connected ? "Mac1 · Tailscale · deepseek-flash" : "Offline · check Tailscale/settings")
                    .font(.system(size: 11, weight: .medium))
                    .foregroundStyle(.secondary)
            }
            Spacer()
            if model.speaking {
                Button {
                    model.interrupt()
                } label: {
                    Label("Stop", systemImage: "stop.fill")
                        .font(.system(size: 12, weight: .bold))
                        .padding(.horizontal, 10)
                        .padding(.vertical, 6)
                        .background(Color.red.opacity(0.85))
                        .foregroundStyle(.white)
                        .clipShape(Capsule())
                }
            }
            Button {
                model.showTasks = true
            } label: {
                Image(systemName: "checklist")
                    .font(.system(size: 16, weight: .semibold))
                    .foregroundStyle(.white.opacity(0.75))
                    .frame(width: 34, height: 34)
            }
            Button {
                model.showSettings = true
            } label: {
                Image(systemName: "gearshape.fill")
                    .font(.system(size: 16, weight: .semibold))
                    .foregroundStyle(.white.opacity(0.75))
                    .frame(width: 34, height: 34)
            }
        }
        .padding(.horizontal, 14)
        .padding(.vertical, 8)
    }

    private var transcript: some View {
        ScrollViewReader { proxy in
            ScrollView {
                LazyVStack(alignment: .leading, spacing: 10) {
                    if model.messages.isEmpty {
                        VStack(spacing: 8) {
                            Image(systemName: "waveform.and.mic")
                                .font(.system(size: 34, weight: .light))
                                .foregroundStyle(.cyan.opacity(0.8))
                            Text("Just talk. Speak over the reply to cut it off.")
                                .font(.system(size: 13, weight: .medium))
                                .foregroundStyle(.secondary)
                                .multilineTextAlignment(.center)
                        }
                        .frame(maxWidth: .infinity)
                        .padding(.top, 80)
                    }
                    ForEach(model.messages) { msg in
                        bubble(msg).id(msg.id)
                    }
                }
                .padding(.horizontal, 12)
                .padding(.vertical, 12)
            }
            .onChange(of: model.messages.count) { _, _ in
                if let last = model.messages.last {
                    withAnimation(.easeOut(duration: 0.18)) {
                        proxy.scrollTo(last.id, anchor: .bottom)
                    }
                }
            }
        }
    }

    private func bubble(_ msg: ChatMessage) -> some View {
        HStack {
            if msg.role == .user { Spacer(minLength: 34) }
            Text(msg.text)
                .font(.system(size: 15, weight: .regular))
                .foregroundStyle(.white)
                .padding(.horizontal, 12)
                .padding(.vertical, 9)
                .background(
                    RoundedRectangle(cornerRadius: 16, style: .continuous)
                        .fill(msg.role == .user ? Color(red: 0.12, green: 0.34, blue: 0.62) : Color.white.opacity(0.09))
                )
            if msg.role == .assistant { Spacer(minLength: 34) }
        }
    }

    private var composer: some View {
        VStack(spacing: 8) {
            HStack(spacing: 8) {
                Circle()
                    .fill(model.processing ? Color.orange : (model.speaking ? Color.cyan : Color.green))
                    .frame(width: 7, height: 7)
                Text(model.status)
                    .font(.system(size: 11, weight: .semibold, design: .monospaced))
                    .foregroundStyle(.white.opacity(0.65))
                    .lineLimit(1)
                Spacer()
                if model.processing {
                    ProgressView().controlSize(.mini)
                }
            }
            .padding(.horizontal, 14)

            HStack(spacing: 8) {
                TextField("Type instead…", text: $draft)
                    .textFieldStyle(.plain)
                    .focused($inputFocused)
                    .font(.system(size: 14))
                    .padding(.horizontal, 12)
                    .padding(.vertical, 9)
                    .background(Color.white.opacity(0.08))
                    .clipShape(Capsule())
                    .onSubmit { submitDraft() }
                if !draft.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
                    Button(action: submitDraft) {
                        Image(systemName: "arrow.up.circle.fill")
                            .font(.system(size: 30))
                            .foregroundStyle(.cyan)
                    }
                }
            }
            .padding(.horizontal, 12)

            HStack(spacing: 14) {
                Button {
                    model.toggleListening()
                } label: {
                    ZStack {
                        Circle()
                            .fill(model.listening ? Color.cyan.opacity(0.18) : Color.white.opacity(0.08))
                            .frame(width: 64, height: 64)
                            .overlay(
                                Circle()
                                    .stroke(model.listening ? Color.cyan.opacity(0.9) : Color.white.opacity(0.25), lineWidth: 2)
                                    .scaleEffect(1.0 + CGFloat(model.level) * 0.35)
                                    .animation(.easeOut(duration: 0.08), value: model.level)
                            )
                        Image(systemName: model.listening ? "mic.fill" : "mic.slash.fill")
                            .font(.system(size: 24, weight: .bold))
                            .foregroundStyle(model.listening ? Color.cyan : Color.white.opacity(0.6))
                    }
                }
                .buttonStyle(.plain)
                .accessibilityLabel(model.listening ? "Listening on" : "Listening off")

                VStack(alignment: .leading, spacing: 3) {
                    Text(model.speaking ? "Speaking — talk to interrupt" : (model.processing ? "Working on it…" : "Listening — full duplex"))
                        .font(.system(size: 13, weight: .bold, design: .rounded))
                        .foregroundStyle(.white)
                    Text(model.listening ? "Mic live · iOS voice-processing AEC" : "Mic paused — tap to resume")
                        .font(.system(size: 11, weight: .medium))
                        .foregroundStyle(.secondary)
                }
                Spacer()
            }
            .padding(.horizontal, 16)
            .padding(.bottom, 8)
        }
        .padding(.top, 8)
        .background(Color(red: 0.05, green: 0.06, blue: 0.09))
    }

    private func submitDraft() {
        let text = draft
        draft = ""
        inputFocused = false
        model.sendText(text)
    }
}

struct SettingsView: View {
    @State var url: String
    @State var token: String
    let onSave: (String, String) -> Void
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        NavigationStack {
            Form {
                Section("Mac phone server (Tailscale)") {
                    TextField("http://100.108.126.3:8799", text: $url)
                        .textInputAutocapitalization(.never)
                        .autocorrectionDisabled()
                        .keyboardType(.URL)
                    TextField("phone_token", text: $token)
                        .textInputAutocapitalization(.never)
                        .autocorrectionDisabled()
                }
                Section {
                    Text("Token is on the Mac at ~/.unreal-agent/phone_token. Server must be reachable over Tailscale on port 8799.")
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                }
            }
            .navigationTitle("SkyPhone Settings")
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Cancel") { dismiss() }
                }
                ToolbarItem(placement: .confirmationAction) {
                    Button("Save") { onSave(url, token) }
                }
            }
        }
    }
}
