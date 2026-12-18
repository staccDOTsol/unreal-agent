import Foundation

struct VoiceTurnResponse: Decodable {
    let transcript: String
    let answer: String
    let src: String?
}

struct ChatResponse: Decodable {
    let answer: String
}

enum APIError: LocalizedError {
    case badStatus(Int, String)
    case badURL

    var errorDescription: String? {
        switch self {
        case .badStatus(let code, let body): return "HTTP \(code): \(body)"
        case .badURL: return "Invalid Mac URL"
        }
    }
}

final class APIClient {
    var baseURL: String
    var token: String
    var fallbackURL: String

    init() {
        let defaults = UserDefaults.standard
        let bundle = Bundle.main
        let url = defaults.string(forKey: "skyphone.url")
            ?? (bundle.object(forInfoDictionaryKey: "SkyPhoneURL") as? String)
            ?? "http://100.108.126.3:8799"
        let fallback = defaults.string(forKey: "skyphone.fallback_url")
            ?? (bundle.object(forInfoDictionaryKey: "SkyPhoneFallbackURL") as? String)
            ?? ""
        let tok = defaults.string(forKey: "skyphone.token")
            ?? (bundle.object(forInfoDictionaryKey: "SkyPhoneToken") as? String)
            ?? ""
        self.baseURL = url.trimmingCharacters(in: .whitespacesAndNewlines)
        self.fallbackURL = fallback.trimmingCharacters(in: .whitespacesAndNewlines)
        self.token = tok.trimmingCharacters(in: .whitespacesAndNewlines)
    }

    private func makeRequest(_ path: String, method: String = "GET", body: Data? = nil, contentType: String? = nil) throws -> URLRequest {
        guard let url = URL(string: baseURL.trimmingCharacters(in: CharacterSet(charactersIn: "/")) + path) else {
            throw APIError.badURL
        }
        var req = URLRequest(url: url)
        req.httpMethod = method
        req.timeoutInterval = 110
        req.setValue(token, forHTTPHeaderField: "X-Sky-Token")
        if let contentType { req.setValue(contentType, forHTTPHeaderField: "Content-Type") }
        req.httpBody = body
        return req
    }

    private func data(for req: URLRequest) async throws -> Data {
        let (data, resp) = try await URLSession.shared.data(for: req)
        if let http = resp as? HTTPURLResponse, !(200...299).contains(http.statusCode) {
            let text = String(data: data.prefix(200), encoding: .utf8) ?? ""
            throw APIError.badStatus(http.statusCode, text)
        }
        return data
    }

    func health() async -> Bool {
        // Try primary (Tailscale); if unreachable, fall back to LAN URL.
        var candidates = [baseURL]
        if !fallbackURL.isEmpty && fallbackURL != baseURL { candidates.append(fallbackURL) }
        for candidate in candidates {
            let saved = baseURL
            baseURL = candidate
            defer { baseURL = saved }
            guard let req = try? makeRequest("/health") else { continue }
            if let _ = try? await data(for: req) {
                baseURL = candidate
                return true
            }
        }
        return false
    }

    func voiceTurn(wav: Data) async throws -> VoiceTurnResponse {
        let req = try makeRequest("/api/voice_turn", method: "POST", body: wav, contentType: "audio/wav")
        let out = try await data(for: req)
        return try JSONDecoder().decode(VoiceTurnResponse.self, from: out)
    }

    func chat(text: String) async throws -> String {
        let body = try JSONSerialization.data(withJSONObject: ["text": text])
        let req = try makeRequest("/api/chat", method: "POST", body: body, contentType: "application/json")
        let out = try await data(for: req)
        return try JSONDecoder().decode(ChatResponse.self, from: out).answer
    }

    func tts(text: String) async throws -> Data {
        let body = try JSONSerialization.data(withJSONObject: ["text": text])
        let req = try makeRequest("/api/tts", method: "POST", body: body, contentType: "application/json")
        return try await data(for: req)
    }
}

struct WorkflowStepItem: Codable, Identifiable {
    let index: Int
    let instruction: String
    let status: String
    let result: String?
    var id: Int { index }
}

struct WorkflowItem: Codable, Identifiable {
    let id: String
    let title: String
    let goal: String
    let status: String
    let current: Int
    let steps: [WorkflowStepItem]
    let nudges: [String]?
    let error: String?
}

struct WorkflowListResponse: Decodable { let workflows: [WorkflowItem] }
struct WorkflowResponse: Decodable { let workflow: WorkflowItem }

extension APIClient {
    func listWorkflows() async throws -> [WorkflowItem] {
        let req = try makeRequest("/api/workflows")
        let out = try await data(for: req)
        return try JSONDecoder().decode(WorkflowListResponse.self, from: out).workflows
    }

    func createWorkflow(goal: String) async throws -> WorkflowItem {
        let body = try JSONSerialization.data(withJSONObject: ["goal": goal])
        let req = try makeRequest("/api/workflows", method: "POST", body: body, contentType: "application/json")
        let out = try await data(for: req)
        return try JSONDecoder().decode(WorkflowResponse.self, from: out).workflow
    }

    func controlWorkflow(id: String, action: String, text: String? = nil) async throws -> WorkflowItem {
        var payload: [String: Any] = ["action": action]
        if let text { payload["text"] = text }
        let body = try JSONSerialization.data(withJSONObject: payload)
        let req = try makeRequest("/api/workflows/\(id)/control", method: "POST", body: body, contentType: "application/json")
        let out = try await data(for: req)
        return try JSONDecoder().decode(WorkflowResponse.self, from: out).workflow
    }
}
