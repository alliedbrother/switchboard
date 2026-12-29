// Generated from api/openapi.yaml by cmd/genclient. Do not edit.
import Foundation

public struct Status: Codable, Equatable, Sendable {
    public let status: String

    public init(status: String) {
        self.status = status
    }
}

public struct PairingCode: Codable, Equatable, Sendable {
    public let code: String
    public let expiresAt: Date

    public init(code: String, expiresAt: Date) {
        self.code = code
        self.expiresAt = expiresAt
    }

    enum CodingKeys: String, CodingKey {
        case code = "code"
        case expiresAt = "expires_at"
    }
}

public struct PairRequest: Codable, Equatable, Sendable {
    public let code: String
    public let deviceName: String?

    public init(code: String, deviceName: String? = nil) {
        self.code = code
        self.deviceName = deviceName
    }

    enum CodingKeys: String, CodingKey {
        case code = "code"
        case deviceName = "device_name"
    }
}

public struct PairResponse: Codable, Equatable, Sendable {
    public let token: String

    public init(token: String) {
        self.token = token
    }
}

public struct Device: Codable, Equatable, Sendable {
    public let id: Int
    public let name: String
    public let createdAt: Date
    public let revoked: Bool

    public init(id: Int, name: String, createdAt: Date, revoked: Bool) {
        self.id = id
        self.name = name
        self.createdAt = createdAt
        self.revoked = revoked
    }

    enum CodingKeys: String, CodingKey {
        case id = "id"
        case name = "name"
        case createdAt = "created_at"
        case revoked = "revoked"
    }
}

public struct DeviceList: Codable, Equatable, Sendable {
    public let devices: [Device]

    public init(devices: [Device]) {
        self.devices = devices
    }
}

public struct Capabilities: Codable, Equatable, Sendable {
    public let readOnly: Bool
    public let send: Bool
    public let realtime: Bool

    public init(readOnly: Bool, send: Bool, realtime: Bool) {
        self.readOnly = readOnly
        self.send = send
        self.realtime = realtime
    }

    enum CodingKeys: String, CodingKey {
        case readOnly = "read_only"
        case send = "send"
        case realtime = "realtime"
    }
}

public struct Account: Codable, Equatable, Sendable {
    public let id: String
    public let name: String
    public let kind: String
    public let addr: String
    public let security: String
    public let user: String
    public let folders: [String]
    public let lastSyncAt: Date
    public let lastError: String
    public let capabilities: Capabilities

    public init(id: String, name: String, kind: String, addr: String, security: String, user: String, folders: [String], lastSyncAt: Date, lastError: String, capabilities: Capabilities) {
        self.id = id
        self.name = name
        self.kind = kind
        self.addr = addr
        self.security = security
        self.user = user
        self.folders = folders
        self.lastSyncAt = lastSyncAt
        self.lastError = lastError
        self.capabilities = capabilities
    }

    enum CodingKeys: String, CodingKey {
        case id = "id"
        case name = "name"
        case kind = "kind"
        case addr = "addr"
        case security = "security"
        case user = "user"
        case folders = "folders"
        case lastSyncAt = "last_sync_at"
        case lastError = "last_error"
        case capabilities = "capabilities"
    }
}

public struct AccountList: Codable, Equatable, Sendable {
    public let accounts: [Account]

    public init(accounts: [Account]) {
        self.accounts = accounts
    }
}

public struct AddAccountRequest: Codable, Equatable, Sendable {
    public let name: String
    public let addr: String
    public let security: String?
    public let user: String
    public let password: String
    public let folders: [String]?

    public init(name: String, addr: String, security: String? = nil, user: String, password: String, folders: [String]? = nil) {
        self.name = name
        self.addr = addr
        self.security = security
        self.user = user
        self.password = password
        self.folders = folders
    }
}

public struct Conversation: Codable, Equatable, Sendable {
    public let id: String
    public let account: String
    public let accountId: String
    public let subject: String
    public let participants: [String]
    public let lastFrom: String
    public let lastAt: Date
    public let messageCount: Int
    public let snippet: String

    public init(id: String, account: String, accountId: String, subject: String, participants: [String], lastFrom: String, lastAt: Date, messageCount: Int, snippet: String) {
        self.id = id
        self.account = account
        self.accountId = accountId
        self.subject = subject
        self.participants = participants
        self.lastFrom = lastFrom
        self.lastAt = lastAt
        self.messageCount = messageCount
        self.snippet = snippet
    }

    enum CodingKeys: String, CodingKey {
        case id = "id"
        case account = "account"
        case accountId = "account_id"
        case subject = "subject"
        case participants = "participants"
        case lastFrom = "last_from"
        case lastAt = "last_at"
        case messageCount = "message_count"
        case snippet = "snippet"
    }
}

public struct ConversationList: Codable, Equatable, Sendable {
    public let conversations: [Conversation]

    public init(conversations: [Conversation]) {
        self.conversations = conversations
    }
}

public struct Message: Codable, Equatable, Sendable {
    public let id: Int
    public let from: String
    public let fromAddr: String
    public let sentAt: Date
    public let subject: String
    public let body: String

    public init(id: Int, from: String, fromAddr: String, sentAt: Date, subject: String, body: String) {
        self.id = id
        self.from = from
        self.fromAddr = fromAddr
        self.sentAt = sentAt
        self.subject = subject
        self.body = body
    }

    enum CodingKeys: String, CodingKey {
        case id = "id"
        case from = "from"
        case fromAddr = "from_addr"
        case sentAt = "sent_at"
        case subject = "subject"
        case body = "body"
    }
}

public struct MessageList: Codable, Equatable, Sendable {
    public let messages: [Message]

    public init(messages: [Message]) {
        self.messages = messages
    }
}

public struct SearchResult: Codable, Equatable, Sendable {
    public let conversation: Conversation
    public let snippet: String

    public init(conversation: Conversation, snippet: String) {
        self.conversation = conversation
        self.snippet = snippet
    }
}

public struct SearchResponse: Codable, Equatable, Sendable {
    public let results: [SearchResult]

    public init(results: [SearchResult]) {
        self.results = results
    }
}

public enum Auth: String, Sendable { case none, device, admin }

public struct HubOperation: Sendable {
    public let id: String, method: String, path: String, auth: Auth, success: Int
    public static let healthz = HubOperation(id: "healthz", method: "GET", path: "/healthz", auth: .none, success: 200)
    public static let createPairingCode = HubOperation(id: "createPairingCode", method: "POST", path: "/v1/pairing-codes", auth: .admin, success: 200)
    public static let pair = HubOperation(id: "pair", method: "POST", path: "/v1/pair", auth: .none, success: 200)
    public static let listDevices = HubOperation(id: "listDevices", method: "GET", path: "/v1/devices", auth: .admin, success: 200)
    public static let revokeDevice = HubOperation(id: "revokeDevice", method: "DELETE", path: "/v1/devices/{id}", auth: .admin, success: 200)
    public static let revokeCurrentDevice = HubOperation(id: "revokeCurrentDevice", method: "DELETE", path: "/v1/devices/current", auth: .device, success: 200)
    public static let listAccounts = HubOperation(id: "listAccounts", method: "GET", path: "/v1/accounts", auth: .device, success: 200)
    public static let addAccount = HubOperation(id: "addAccount", method: "POST", path: "/v1/accounts", auth: .device, success: 201)
    public static let removeAccount = HubOperation(id: "removeAccount", method: "DELETE", path: "/v1/accounts/{id}", auth: .device, success: 200)
    public static let listConversations = HubOperation(id: "listConversations", method: "GET", path: "/v1/conversations", auth: .device, success: 200)
    public static let listMessages = HubOperation(id: "listMessages", method: "GET", path: "/v1/conversations/{id}/messages", auth: .device, success: 200)
    public static let search = HubOperation(id: "search", method: "GET", path: "/v1/search", auth: .device, success: 200)
    public static let sync = HubOperation(id: "sync", method: "POST", path: "/v1/sync", auth: .device, success: 200)
}
