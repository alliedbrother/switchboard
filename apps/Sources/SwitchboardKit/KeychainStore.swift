import Foundation
import Security

/// Stores the device token in the macOS/iOS Keychain; the hub URL is not secret.
public final class KeychainStore: CredentialStore, @unchecked Sendable {
    private let service: String
    private let defaults: UserDefaults

    public init(service: String = "app.switchboard.device", defaults: UserDefaults = .standard) {
        self.service = service
        self.defaults = defaults
    }

    private var query: [String: Any] {
        [kSecClass as String: kSecClassGenericPassword, kSecAttrService as String: service, kSecAttrAccount as String: "hub-token"]
    }

    public func load() -> (hub: URL, token: String)? {
        var q = query
        q[kSecReturnData as String] = true
        q[kSecMatchLimit as String] = kSecMatchLimitOne
        var out: AnyObject?
        guard SecItemCopyMatching(q as CFDictionary, &out) == errSecSuccess,
              let data = out as? Data, let token = String(data: data, encoding: .utf8),
              let hub = defaults.string(forKey: service + ".hub").flatMap(URL.init(string:))
        else { return nil }
        return (hub, token)
    }

    public func save(hub: URL, token: String) throws {
        SecItemDelete(query as CFDictionary)
        var q = query
        q[kSecValueData as String] = Data(token.utf8)
        q[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
        let status = SecItemAdd(q as CFDictionary, nil)
        guard status == errSecSuccess else { throw HubError.badRequest("Keychain refused the token (\(status))") }
        defaults.set(hub.absoluteString, forKey: service + ".hub")
    }

    public func clear() {
        SecItemDelete(query as CFDictionary)
        defaults.removeObject(forKey: service + ".hub")
    }
}
