import Foundation
import Observation
import SwitchboardKit

/// Holds the pairing; the inbox exists only while this Mac is paired with a hub.
@MainActor @Observable
public final class Session {
    public private(set) var inbox: InboxModel?
    public private(set) var accounts: AccountsModel?
    public private(set) var client: HubClient?
    public private(set) var pairingError: String?
    public private(set) var notice: String?
    private let store: CredentialStore
    private let deviceName: String
    private let makeClient: @Sendable (URL, String?) -> HubClient

    public init(store: CredentialStore, deviceName: String = Host.current().localizedName ?? "Mac",
                makeClient: @escaping @Sendable (URL, String?) -> HubClient = { HubClient(baseURL: $0, token: $1) }) {
        self.store = store
        self.deviceName = deviceName
        self.makeClient = makeClient
        if let saved = store.load() { attach(makeClient(saved.hub, saved.token)) }
    }

    /// `--ephemeral` keeps the pairing in memory instead of the Keychain and
    /// `--pair-link <switchboard://pair?...>` pairs at launch; both exist for scripted runs.
    public static func fromLaunchArguments(_ args: [String]) -> Session {
        let s = Session(store: args.contains("--ephemeral") ? MemoryCredentialStore() : KeychainStore())
        if let i = args.firstIndex(of: "--pair-link"), i + 1 < args.count {
            let link = args[i + 1]
            Task { await s.pair(hub: link, code: "") }
        }
        return s
    }

    private func attach(_ c: HubClient) {
        client = c
        inbox = InboxModel(service: c)
        accounts = AccountsModel(service: c)
    }

    /// Accepts a full pairing link, or a hub address plus a typed code.
    public func pair(hub: String, code: String) async {
        pairingError = nil
        if let link = PairingLink(string: hub) {
            await redeem(hub: link.hub, code: link.code)
            return
        }
        guard let url = URL(string: hub.trimmingCharacters(in: .whitespaces)), url.host != nil, ["http", "https"].contains(url.scheme) else {
            pairingError = "Enter the hub address, such as https://hub.example.net."
            return
        }
        await redeem(hub: url, code: code)
    }

    /// Pairs from a picture of the QR code printed by `switchboard-hub pair`.
    public func pair(qrImage data: Data) async {
        guard let link = PairingLink(qrImage: data) else {
            pairingError = "That picture has no Switchboard pairing code, or its hub address is not private or https."
            return
        }
        pairingError = nil
        await redeem(hub: link.hub, code: link.code)
    }

    private func redeem(hub: URL, code: String) async {
        guard TransportPolicy.allows(hub) else {
            pairingError = HubError.insecureTransport(hub.host() ?? hub.absoluteString).errorDescription
            return
        }
        do {
            let token = try await makeClient(hub, nil).pair(code: code, deviceName: deviceName)
            try store.save(hub: hub, token: token)
            attach(makeClient(hub, token))
        } catch {
            pairingError = (error as? LocalizedError)?.errorDescription ?? "\(error)"
        }
    }

    /// Drops the pairing on this Mac only; the hub still lists this device.
    public func forget(notice: String? = nil) {
        store.clear()
        inbox = nil; accounts = nil; client = nil
        self.notice = notice
    }

    /// Asks the hub to revoke this device, then forgets the pairing. If the hub cannot be reached
    /// the pairing stays, so the device is never left active at the hub without a way to revoke it.
    public func revokeAndForget() async {
        guard let client else { return }
        do {
            try await client.revokeThisDevice()
            forget(notice: "This Mac was removed from the hub.")
        } catch HubError.unauthorized {
            forget(notice: "The hub had already removed this Mac.")
        } catch {
            notice = "Could not revoke at the hub: \((error as? LocalizedError)?.errorDescription ?? "\(error)"). This Mac is still paired."
        }
    }
}
