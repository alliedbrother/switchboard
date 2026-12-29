import Foundation

/// What a pairing QR code or typed link carries: switchboard://pair?hub=<https url>&code=<code>.
public struct PairingLink: Equatable, Sendable {
    public let hub: URL
    public let code: String

    public init?(string: String) {
        guard let c = URLComponents(string: string.trimmingCharacters(in: .whitespacesAndNewlines)),
              c.scheme == "switchboard", c.host == "pair",
              let hub = c.queryItems?.first(where: { $0.name == "hub" })?.value,
              let url = URL(string: hub), let scheme = url.scheme, ["http", "https"].contains(scheme), url.host != nil,
              let code = c.queryItems?.first(where: { $0.name == "code" })?.value, !code.isEmpty
        else { return nil }
        self.hub = url
        self.code = code
    }
}

/// Keeps the hub address and this device's token. The Mac app uses the Keychain;
/// tests use an in-memory store so they never touch real credentials.
public protocol CredentialStore: Sendable {
    func load() -> (hub: URL, token: String)?
    func save(hub: URL, token: String) throws
    func clear()
}

/// Keeps credentials only for the life of the process.
public final class MemoryCredentialStore: CredentialStore, @unchecked Sendable {
    private let lock = NSLock()
    private var saved: (hub: URL, token: String)?
    public init() {}
    public func load() -> (hub: URL, token: String)? { lock.withLock { saved } }
    public func save(hub: URL, token: String) throws { lock.withLock { saved = (hub, token) } }
    public func clear() { lock.withLock { saved = nil } }
}
