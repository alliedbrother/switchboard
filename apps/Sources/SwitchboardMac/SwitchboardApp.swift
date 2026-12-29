import SwiftUI
import SwitchboardKit

@main
struct SwitchboardApp: App {
    @State private var session = Session()

    var body: some Scene {
        WindowGroup("Switchboard") {
            Group {
                if let inbox = session.inbox {
                    InboxView(inbox: inbox, onUnpair: { session.unpair() })
                } else {
                    PairingView(session: session)
                }
            }
            .frame(minWidth: 820, minHeight: 520)
        }
    }
}

/// Holds the pairing; the inbox exists only while this Mac is paired with a hub.
@MainActor @Observable
final class Session {
    var inbox: InboxModel?
    var pairingError: String?
    private let store: CredentialStore

    /// `--ephemeral` keeps the token in memory instead of the Keychain and
    /// `--pair-link <switchboard://pair?...>` pairs at launch; both exist for scripted runs.
    init() {
        let args = CommandLine.arguments
        let store: CredentialStore = args.contains("--ephemeral") ? MemoryCredentialStore() : KeychainStore()
        self.store = store
        if let saved = store.load() {
            inbox = InboxModel(service: HubClient(baseURL: saved.hub, token: saved.token))
        } else if let i = args.firstIndex(of: "--pair-link"), i + 1 < args.count {
            let link = args[i + 1]
            Task { await pair(hub: link, code: "") }
        }
    }

    /// Accepts either a full pairing link or a hub address plus a typed code.
    func pair(hub: String, code: String) async {
        pairingError = nil
        let link = PairingLink(string: hub)
        let typed = URL(string: hub.trimmingCharacters(in: .whitespaces))
        guard let url = link?.hub ?? typed.flatMap({ $0.host != nil && ["http", "https"].contains($0.scheme) ? $0 : nil }) else {
            pairingError = "Enter the hub address, such as https://hub.example.net."
            return
        }
        do {
            let name = Host.current().localizedName ?? "Mac"
            let token = try await HubClient(baseURL: url).pair(code: link?.code ?? code, deviceName: name)
            try store.save(hub: url, token: token)
            inbox = InboxModel(service: HubClient(baseURL: url, token: token))
        } catch {
            pairingError = (error as? LocalizedError)?.errorDescription ?? "\(error)"
        }
    }

    func unpair() {
        store.clear()
        inbox = nil
    }
}

struct PairingView: View {
    let session: Session
    @State private var hub = ""
    @State private var code = ""

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            Text("Pair with your hub").font(.title2.bold())
            Text("Run “switchboard-hub pair” on the hub and enter the address and the one-time code it prints.")
                .foregroundStyle(.secondary)
            TextField("Hub address", text: $hub, prompt: Text("https://hub.example.net")).textFieldStyle(.roundedBorder)
            TextField("Pairing code", text: $code, prompt: Text("XXXXX-XXXXX-XXXXX")).textFieldStyle(.roundedBorder)
            if let e = session.pairingError { Text(e).foregroundStyle(.red) }
            Button("Pair") { Task { await session.pair(hub: hub, code: code) } }
                .buttonStyle(.borderedProminent)
                .disabled(hub.isEmpty || (code.isEmpty && PairingLink(string: hub) == nil))
                .keyboardShortcut(.defaultAction)
        }
        .padding(32)
        .frame(maxWidth: 460)
    }
}

struct InboxView: View {
    @Bindable var inbox: InboxModel
    let onUnpair: () -> Void
    @State private var selection: String?

    var body: some View {
        NavigationSplitView {
            List(selection: $selection) {
                if inbox.isSearching {
                    ForEach(inbox.results) { r in
                        ConversationRow(c: r.conversation, snippet: r.snippet).tag(r.conversation.id)
                    }
                } else {
                    ForEach(inbox.conversations) { c in
                        ConversationRow(c: c, snippet: c.snippet).tag(c.id)
                    }
                }
            }
            .overlay {
                if case .failed(let m) = inbox.state {
                    ContentUnavailableView("Inbox unavailable", systemImage: "wifi.exclamationmark", description: Text(m))
                } else if inbox.isSearching && inbox.results.isEmpty && inbox.state == .idle {
                    ContentUnavailableView.search(text: inbox.query)
                } else if !inbox.isSearching && inbox.conversations.isEmpty && inbox.state == .idle {
                    ContentUnavailableView("No conversations yet", systemImage: "tray", description: Text("Press Sync to read your mail."))
                }
            }
            .navigationSplitViewColumnWidth(min: 280, ideal: 340)
            .toolbar {
                ToolbarItem {
                    Button { Task { await inbox.syncAndRefresh() } } label: { Label("Sync", systemImage: "arrow.clockwise") }
                        .disabled(inbox.state == .loading)
                }
                ToolbarItem { Button("Unpair", action: onUnpair) }
            }
        } detail: {
            if let id = selection {
                ThreadView(messages: inbox.messages).task(id: id) { await inbox.open(id) }
            } else {
                ContentUnavailableView("Select a conversation", systemImage: "envelope")
            }
        }
        .searchable(text: $inbox.query, prompt: "Search mail")
        .task(id: inbox.query) {
            // Wait briefly so typing does not fire one request per keystroke.
            try? await Task.sleep(for: .milliseconds(250))
            if !Task.isCancelled { await inbox.runSearch() }
        }
        .task { await inbox.refresh() }
    }
}

struct ConversationRow: View {
    let c: Conversation
    let snippet: String

    var body: some View {
        VStack(alignment: .leading, spacing: 3) {
            HStack {
                Text(c.lastFrom).font(.headline).lineLimit(1)
                Spacer()
                Text(c.lastAt, format: .dateTime.month(.abbreviated).day()).font(.caption).foregroundStyle(.secondary)
            }
            HStack {
                Text(c.subject).lineLimit(1)
                if c.messageCount > 1 { Text("\(c.messageCount)").font(.caption2).padding(.horizontal, 5).background(.quaternary, in: Capsule()) }
            }
            Text(snippet).font(.caption).foregroundStyle(.secondary).lineLimit(2)
        }
        .padding(.vertical, 3)
    }
}

struct ThreadView: View {
    let messages: [Message]

    var body: some View {
        ScrollView {
            LazyVStack(alignment: .leading, spacing: 18) {
                ForEach(messages) { m in
                    VStack(alignment: .leading, spacing: 6) {
                        HStack {
                            Text(m.from.isEmpty ? m.fromAddr : m.from).font(.headline)
                            Spacer()
                            Text(m.sentAt, format: .dateTime.month().day().hour().minute()).font(.caption).foregroundStyle(.secondary)
                        }
                        Text(m.body).textSelection(.enabled)
                    }
                    Divider()
                }
            }
            .padding(20)
        }
        .navigationTitle(messages.first?.subject ?? "")
    }
}
