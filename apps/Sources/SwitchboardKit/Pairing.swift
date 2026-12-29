import CoreImage
import Foundation

/// What a pairing QR code or typed link carries: switchboard://pair?hub=<url>&code=<code>.
public struct PairingLink: Equatable, Sendable {
    public let hub: URL
    public let code: String

    public init?(string: String) {
        guard let c = URLComponents(string: string.trimmingCharacters(in: .whitespacesAndNewlines)),
              c.scheme == "switchboard", c.host == "pair",
              let hub = c.queryItems?.first(where: { $0.name == "hub" })?.value,
              let url = URL(string: hub), TransportPolicy.allows(url),
              let code = c.queryItems?.first(where: { $0.name == "code" })?.value, !code.isEmpty
        else { return nil }
        self.hub = url
        self.code = code
    }

    /// Reads the pairing link from a picture of the QR code the hub printed.
    public init?(qrImage data: Data) {
        guard let image = CIImage(data: data),
              let detector = CIDetector(ofType: CIDetectorTypeQRCode, context: nil, options: [CIDetectorAccuracy: CIDetectorAccuracyHigh])
        else { return nil }
        for case let f as CIQRCodeFeature in detector.features(in: image) {
            if let s = f.messageString, let link = PairingLink(string: s) {
                self = link
                return
            }
        }
        return nil
    }
}

/// Keeps the hub address and this device's token together. The apps use the
/// Keychain; tests use an in-memory store so they never touch real credentials.
public protocol CredentialStore: Sendable {
    func load() -> (hub: URL, token: String)?
    func save(hub: URL, token: String) throws
    /// Removes the pairing. An absent pairing is not a failure; a store that cannot delete throws.
    func clear() throws
}

/// Keeps credentials only for the life of the process.
public final class MemoryCredentialStore: CredentialStore, @unchecked Sendable {
    private let lock = NSLock()
    private var saved: (hub: URL, token: String)?
    public init() {}
    public func load() -> (hub: URL, token: String)? { lock.withLock { saved } }
    public func save(hub: URL, token: String) throws { lock.withLock { saved = (hub, token) } }
    public func clear() throws { lock.withLock { saved = nil } }
}
