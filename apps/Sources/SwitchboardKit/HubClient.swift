import Foundation

/// Talks to the hub API in api/openapi.yaml.
public struct HubClient: Sendable {
    public let baseURL: URL
    public let token: String?
    private let session: URLSession

    public init(baseURL: URL, token: String? = nil, session: URLSession = .shared) {
        self.baseURL = baseURL
        self.token = token
        self.session = session
    }

    static let decoder: JSONDecoder = {
        let d = JSONDecoder()
        // The hub writes RFC 3339 with or without fractional seconds.
        d.dateDecodingStrategy = .custom { dec in
            let s = try dec.singleValueContainer().decode(String.self)
            let f = ISO8601DateFormatter()
            f.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
            if let d = f.date(from: s) { return d }
            f.formatOptions = [.withInternetDateTime]
            if let d = f.date(from: s) { return d }
            throw DecodingError.dataCorrupted(.init(codingPath: dec.codingPath, debugDescription: "bad date \(s)"))
        }
        return d
    }()

    private func request(_ method: String, _ path: String, query: [URLQueryItem] = [], body: Data? = nil) async throws -> Data {
        var comps = URLComponents(url: baseURL.appending(path: path), resolvingAgainstBaseURL: false)!
        if !query.isEmpty { comps.queryItems = query }
        var req = URLRequest(url: comps.url!)
        req.httpMethod = method
        req.httpBody = body
        if body != nil { req.setValue("application/json", forHTTPHeaderField: "Content-Type") }
        if let token { req.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization") }
        let data: Data, resp: URLResponse
        do { (data, resp) = try await session.data(for: req) } catch {
            throw HubError.unreachable((error as? URLError)?.localizedDescription ?? "\(error)")
        }
        let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
        guard (200..<300).contains(code) else {
            let msg = (try? JSONDecoder().decode([String: String].self, from: data))?["error"] ?? ""
            switch code {
            case 401: throw HubError.unauthorized
            case 403: throw HubError.pairingRejected
            case 400: throw HubError.badRequest(msg)
            default: throw HubError.server(code, msg)
            }
        }
        return data
    }

    /// Exchanges a pairing code for this device's token.
    public func pair(code: String, deviceName: String) async throws -> String {
        let body = try JSONSerialization.data(withJSONObject: ["code": code, "device_name": deviceName])
        let data = try await request("POST", "v1/pair", body: body)
        return try Self.decoder.decode(PairResponse.self, from: data).token
    }

    public func conversations(limit: Int = 50, offset: Int = 0) async throws -> [Conversation] {
        let data = try await request("GET", "v1/conversations", query: [
            .init(name: "limit", value: String(limit)), .init(name: "offset", value: String(offset)),
        ])
        return try Self.decoder.decode(ConversationList.self, from: data).conversations
    }

    public func messages(conversationID: String) async throws -> [Message] {
        let data = try await request("GET", "v1/conversations/\(conversationID)/messages")
        return try Self.decoder.decode(MessageList.self, from: data).messages
    }

    public func search(_ query: String) async throws -> [SearchResult] {
        let data = try await request("GET", "v1/search", query: [.init(name: "q", value: query)])
        return try Self.decoder.decode(SearchResponse.self, from: data).results
    }

    /// Asks the hub to read new mail now.
    public func sync() async throws {
        _ = try await request("POST", "v1/sync")
    }
}
