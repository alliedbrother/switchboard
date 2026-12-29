import Foundation

public struct Conversation: Codable, Identifiable, Equatable, Sendable {
    public let id: String
    public let account: String
    public let subject: String
    public let participants: [String]
    public let lastFrom: String
    public let lastAt: Date
    public let messageCount: Int
    public let snippet: String

    enum CodingKeys: String, CodingKey {
        case id, account, subject, participants, snippet
        case lastFrom = "last_from"
        case lastAt = "last_at"
        case messageCount = "message_count"
    }
}

public struct Message: Codable, Identifiable, Equatable, Sendable {
    public let id: Int
    public let from: String
    public let fromAddr: String
    public let sentAt: Date
    public let subject: String
    public let body: String

    enum CodingKeys: String, CodingKey {
        case id, from, subject, body
        case fromAddr = "from_addr"
        case sentAt = "sent_at"
    }
}

public struct SearchResult: Codable, Identifiable, Equatable, Sendable {
    public let conversation: Conversation
    /// The matching text with the matched words wrapped in square brackets.
    public let snippet: String
    public var id: String { conversation.id }
}

struct ConversationList: Codable { let conversations: [Conversation] }
struct MessageList: Codable { let messages: [Message] }
struct SearchResponse: Codable { let results: [SearchResult] }
struct PairResponse: Codable { let token: String }

public enum HubError: Error, Equatable, LocalizedError {
    case unauthorized
    case pairingRejected
    case badRequest(String)
    case server(Int, String)
    case unreachable(String)

    public var errorDescription: String? {
        switch self {
        case .unauthorized: "This device is no longer paired with the hub."
        case .pairingRejected: "The pairing code is wrong, used or expired."
        case .badRequest(let m): m
        case .server(let c, let m): "The hub answered \(c): \(m)"
        case .unreachable(let m): "The hub cannot be reached: \(m)"
        }
    }
}
