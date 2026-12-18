import Combine
import Foundation
import SwiftUI

struct ChatMessage: Identifiable, Equatable {
    enum Role { case user, assistant }
    let id = UUID()
    let role: Role
    let text: String
    let time = Date()
}

@MainActor
final class ChatModel: ObservableObject {
    @Published var messages: [ChatMessage] = []
    @Published var status: String = "Connecting…"
    @Published var connected = false
    @Published var processing = false
    @Published var listening = false
    @Published var speaking = false
    @Published var level: Float = 0
    @Published var baseURL: String
    @Published var token: String
    @Published var showSettings = false
    @Published var showTasks = false
    @Published var workflows: [WorkflowItem] = []
    @Published var tasksError: String = ""

    let voice = VoiceEngine()
    private let api: APIClient
    private var currentTask: Task<Void, Never>?
    private var cancellables = Set<AnyCancellable>()

    init() {
        let api = APIClient()
        self.api = api
        self.baseURL = api.baseURL
        self.token = api.token
        voice.onUtterance = { [weak self] wav in
            self?.handleVoice(wav)
        }
        voice.$isListening.receive(on: RunLoop.main).sink { [weak self] v in self?.listening = v }.store(in: &cancellables)
        voice.$isSpeaking.receive(on: RunLoop.main).sink { [weak self] v in self?.speaking = v }.store(in: &cancellables)
        voice.$level.receive(on: RunLoop.main).sink { [weak self] v in self?.level = v }.store(in: &cancellables)
    }

    func start() {
        #if targetEnvironment(simulator)
        // Simulator AVAudioSession init hangs main thread; keep UI usable for
        // layout/health tests. Physical devices enable full duplex mic below.
        status = "Simulator preview · checking Mac…"
        #else
        do {
            try voice.start()
        } catch {
            status = "Mic error: \(error.localizedDescription)"
        }
        #endif
        Task { await checkHealth() }
        startHealthLoop()
    }

    private var healthTimer: Timer?
    private func startHealthLoop() {
        healthTimer?.invalidate()
        healthTimer = Timer.scheduledTimer(withTimeInterval: 15, repeats: true) { [weak self] _ in
            Task { await self?.checkHealth() }
        }
    }

    func checkHealth() async {
        let ok = await api.health()
        connected = ok
        if ok { baseURL = api.baseURL }
        status = ok ? "Ready · Tap mic or just talk" : "Mac unreachable at \(api.baseURL)"
    }

    func toggleListening() {
        if voice.isListening {
            voice.stop()
        } else {
            do { try voice.start() } catch { status = "Mic error: \(error.localizedDescription)" }
        }
    }

    func applySettings(url: String, token: String) {
        let u = url.trimmingCharacters(in: .whitespacesAndNewlines)
        let t = token.trimmingCharacters(in: .whitespacesAndNewlines)
        baseURL = u
        self.token = t
        api.baseURL = u
        api.token = t
        UserDefaults.standard.set(u, forKey: "skyphone.url")
        UserDefaults.standard.set(t, forKey: "skyphone.token")
        Task { await checkHealth() }
    }

    private func handleVoice(_ wav: Data) {
        currentTask?.cancel()
        voice.stopSpeaking()
        currentTask = Task { [weak self] in
            await self?.processVoice(wav)
        }
    }

    private func processVoice(_ wav: Data) async {
        processing = true
        status = "Transcribing…"
        let t0 = Date()
        defer { if !Task.isCancelled { processing = false } }
        do {
            let turn = try await api.voiceTurn(wav: wav)
            if Task.isCancelled { return }
            let transcript = turn.transcript.trimmingCharacters(in: .whitespacesAndNewlines)
            if !transcript.isEmpty {
                messages.append(ChatMessage(role: .user, text: transcript))
            }
            let answer = turn.answer.trimmingCharacters(in: .whitespacesAndNewlines)
            guard !answer.isEmpty else {
                status = transcript.isEmpty ? "Didn't catch that — try again" : "No answer"
                return
            }
            messages.append(ChatMessage(role: .assistant, text: answer))
            status = "Speaking…"
            let audio = try await api.tts(text: answer)
            if Task.isCancelled { return }
            voice.play(wav: audio)
            let ms = Int(Date().timeIntervalSince(t0) * 1000)
            status = "Ready · \(ms)ms"
        } catch is CancellationError {
        } catch {
            if !Task.isCancelled { status = "Error: \(error.localizedDescription)" }
        }
    }

    func sendText(_ raw: String) {
        let text = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !text.isEmpty else { return }
        currentTask?.cancel()
        voice.stopSpeaking()
        messages.append(ChatMessage(role: .user, text: text))
        currentTask = Task { [weak self] in
            guard let self else { return }
            self.processing = true
            self.status = "Thinking…"
            defer { if !Task.isCancelled { self.processing = false } }
            do {
                let answer = try await self.api.chat(text: text)
                if Task.isCancelled { return }
                let clean = answer.trimmingCharacters(in: .whitespacesAndNewlines)
                guard !clean.isEmpty else { return }
                self.messages.append(ChatMessage(role: .assistant, text: clean))
                self.status = "Speaking…"
                let audio = try await self.api.tts(text: clean)
                if Task.isCancelled { return }
                self.voice.play(wav: audio)
                self.status = "Ready"
            } catch {
                if !Task.isCancelled { self.status = "Error: \(error.localizedDescription)" }
            }
        }
    }

    func refreshWorkflows() async {
        do {
            workflows = try await api.listWorkflows()
            tasksError = ""
        } catch {
            tasksError = error.localizedDescription
        }
    }

    func createWorkflow(goal: String) async {
        let text = goal.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !text.isEmpty else { return }
        do {
            _ = try await api.createWorkflow(goal: text)
            await refreshWorkflows()
        } catch {
            tasksError = error.localizedDescription
        }
    }

    func controlWorkflow(_ id: String, action: String, text: String? = nil) async {
        do {
            _ = try await api.controlWorkflow(id: id, action: action, text: text)
            await refreshWorkflows()
        } catch {
            tasksError = error.localizedDescription
        }
    }

    func interrupt() {
        currentTask?.cancel()
        voice.stopSpeaking()
        processing = false
        status = "Interrupted"
    }
}
