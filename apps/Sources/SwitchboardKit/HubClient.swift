import Foundation

/// Never follows a redirect: a redirect could carry the device token to another host.
final class NoRedirect: NSObject, URLSessionTaskDelegate, @unchecked Sendable {
    func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest, completionHandler: @escaping (URLRequest?) -> Void) {
        completionHandler(nil)
    }
}

/// Talks to the hub through the operations generated from api/openapi.yaml.
public struct HubClient: Sendable {
    public let baseURL: URL
    public let token: String?
    private let session: URLSession

    /// `protocols` lets tests serve canned responses through the same redirect-refusing session.
    public static func makeSession(protocols: [AnyClass] = []) -> URLSession {
        let cfg = URLSessionConfiguration.ephemeral
        if !protocols.isEmpty { cfg.protocolClasses = protocols }
        return URLSession(configuration: cfg, delegate: NoRedirect(), delegateQueue: nil)
    }

    public init(baseURL: URL, token: String? = nil, session: URLSession = HubClient.makeSession()) {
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

    private func call<T: Decodable>(_ op: HubOperation, as: T.Type, path: [String: String] = [:], query: [URLQueryItem] = [],
                                    body: (any Encodable)? = nil) async throws -> T {
        let data = try await raw(op, path: path, query: query, body: body)
        do { return try Self.decoder.decode(T.self, from: data) } catch {
            throw HubError.server(op.success, "unreadable response: \(error)")
        }
    }

    private func raw(_ op: HubOperation, path: [String: String], query: [URLQueryItem], body: (any Encodable)?) async throws -> Data {
        guard TransportPolicy.allows(baseURL) else { throw HubError.insecureTransport(baseURL.host() ?? baseURL.absoluteString) }
        var p = op.path
        for (k, v) in path { p = p.replacingOccurrences(of: "{\(k)}", with: v.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed) ?? v) }
        var comps = URLComponents(url: baseURL.appending(path: p), resolvingAgainstBaseURL: false)!
        if !query.isEmpty { comps.queryItems = query }
        var req = URLRequest(url: comps.url!)
        req.httpMethod = op.method
        if let body {
            req.httpBody = try JSONEncoder().encode(body)
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        }
        if op.auth != .none, let token { req.setValue("Bearer \(token)", forHTTPHeaderField: "Authorization") }
        let data: Data, resp: URLResponse
        do { (data, resp) = try await session.data(for: req) } catch {
            if (error as? URLError)?.code == .cancelled { throw CancellationError() }
            throw HubError.unreachable((error as? URLError)?.localizedDescription ?? "\(error)")
        }
        let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
        guard code == op.success else {
            let msg = (try? JSONDecoder().decode([String: String].self, from: data))?["error"] ?? ""
            switch code {
            case 301, 302, 303, 307, 308: throw HubError.redirected
            case 401: throw HubError.unauthorized
            case 403: throw HubError.pairingRejected
            case 400: throw HubError.badRequest(msg)
            case 409, 422: throw HubError.accountRejected(msg)
            default: throw HubError.server(code, msg)
            }
        }
        return data
    }

    /// Exchanges a pairing code for this device's token.
    public func pair(code: String, deviceName: String) async throws -> String {
        try await call(.pair, as: PairResponse.self, body: PairRequest(code: code, deviceName: deviceName)).token
    }

    public func conversations(account: String? = nil, limit: Int = 50, offset: Int = 0) async throws -> [Conversation] {
        var q = [URLQueryItem(name: "limit", value: String(limit)), URLQueryItem(name: "offset", value: String(offset))]
        if let account { q.append(URLQueryItem(name: "account", value: account)) }
        return try await call(.listConversations, as: ConversationList.self, query: q).conversations
    }

    public func messages(conversationID: String) async throws -> [Message] {
        try await call(.listMessages, as: MessageList.self, path: ["id": conversationID]).messages
    }

    public func search(_ query: String) async throws -> [SearchResult] {
        try await call(.search, as: SearchResponse.self, query: [URLQueryItem(name: "q", value: query)]).results
    }

    /// Asks the hub to read new mail now.
    public func sync() async throws {
        _ = try await call(.sync, as: Status.self)
    }

    public func accounts() async throws -> [Account] {
        try await call(.listAccounts, as: AccountList.self).accounts
    }

    public func addAccount(name: String, server: String, security: String, user: String, password: String) async throws -> Account {
        try await call(.addAccount, as: Account.self,
                       body: AddAccountRequest(name: name, addr: server, security: security, user: user, password: password))
    }

    public func removeAccount(id: String) async throws {
        _ = try await call(.removeAccount, as: Status.self, path: ["id": id])
    }

    /// Removes this device's access at the hub; its token stops working.
    public func revokeThisDevice() async throws {
        _ = try await call(.revokeCurrentDevice, as: Status.self)
    }
}
