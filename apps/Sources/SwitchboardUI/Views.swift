import SwiftUI
import UniformTypeIdentifiers
import SwitchboardKit

public struct RootView: View {
    let session: Session
    public init(session: Session) { self.session = session }

    public var body: some View {
        if let inbox = session.inbox, let accounts = session.accounts {
            MainView(session: session, inbox: inbox, accounts: accounts)
        } else {
            PairingView(session: session)
        }
    }
}

public struct PairingView: View {
    let session: Session
    @State private var hub = ""
    @State private var code = ""
    @State private var choosing = false

    public init(session: Session) { self.session = session }

    public var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            Text("Pair with your hub").font(.title2.bold())
            Text("Run “switchboard-hub pair -qr pairing.png” on the hub, then choose that picture. Or enter the address and the one-time code it prints.")
                .foregroundStyle(.secondary)
            Button("Choose QR picture…") { choosing = true }
            Divider()
            TextField("Hub address", text: $hub, prompt: Text("https://hub.example.net")).textFieldStyle(.roundedBorder)
            TextField("Pairing code", text: $code, prompt: Text("XXXXX-XXXXX-XXXXX")).textFieldStyle(.roundedBorder)
            if let n = session.notice { Text(n).foregroundStyle(.secondary) }
            if let e = session.pairingError { Text(e).foregroundStyle(.red) }
            Button("Pair") { Task { await session.pair(hub: hub, code: code) } }
                .buttonStyle(.borderedProminent)
                .disabled(hub.isEmpty || (code.isEmpty && PairingLink(string: hub) == nil))
                .keyboardShortcut(.defaultAction)
        }
        .padding(32)
        .frame(maxWidth: 460)
        .fileImporter(isPresented: $choosing, allowedContentTypes: [.image]) { result in
            guard case .success(let url) = result else { return }
            let scoped = url.startAccessingSecurityScopedResource()
            defer { if scoped { url.stopAccessingSecurityScopedResource() } }
            if let data = try? Data(contentsOf: url) { Task { await session.pair(qrImage: data) } }
        }
    }
}

enum Sidebar: Hashable { case all, account(String), manage }

public struct MainView: View {
    let session: Session
    @Bindable var inbox: InboxModel
    let accounts: AccountsModel
    @State private var sidebar: Sidebar? = .all
    @State private var selection: String?

    public init(session: Session, inbox: InboxModel, accounts: AccountsModel, selection: String? = nil) {
        self.session = session; self.inbox = inbox; self.accounts = accounts
        _selection = State(initialValue: selection)
    }

    public var body: some View {
        Group {
            if sidebar == .manage {
                NavigationSplitView { sidebarList } detail: { AccountsView(model: accounts, onChanged: { Task { await inbox.refresh() } }) }
            } else {
                NavigationSplitView { sidebarList } content: { conversationList } detail: { detail }
            }
        }
        .searchable(text: $inbox.query, prompt: "Search mail")
        .task(id: inbox.query) {
            try? await Task.sleep(for: .milliseconds(250)) // one request per pause, not per keystroke
            if !Task.isCancelled { await inbox.runSearch() }
        }
        .task { await accounts.refresh(); await inbox.refresh() }
        .onChange(of: inbox.unauthorized) { _, gone in
            if gone { session.forget(notice: "The hub no longer accepts this Mac. Pair again to continue.") }
        }
    }

    var sidebarList: some View {
        List(selection: $sidebar) {
            Section("Mail") {
                Label("All mail", systemImage: "tray.full").tag(Sidebar.all)
                ForEach(accounts.accounts.value) { a in
                    Label(a.name, systemImage: "envelope").tag(Sidebar.account(a.id))
                }
            }
            Section { Label("Accounts…", systemImage: "gearshape").tag(Sidebar.manage) }
        }
        .navigationSplitViewColumnWidth(min: 170, ideal: 190)
        .onChange(of: sidebar) { _, new in
            switch new {
            case .account(let id): inbox.accountFilter = id
            case .all: inbox.accountFilter = nil
            default: return
            }
            selection = nil
            Task { await inbox.refresh() }
        }
        .safeAreaInset(edge: .bottom) {
            VStack(alignment: .leading, spacing: 4) {
                if let n = session.notice { Text(n).font(.caption).foregroundStyle(.secondary) }
                Menu("This Mac") {
                    Button("Forget on this Mac") { session.forget() }
                    Button("Revoke this Mac at the hub") { Task { await session.revokeAndForget() } }
                }.menuStyle(.borderlessButton)
            }.padding(8)
        }
    }

    var conversationList: some View {
        List(selection: $selection) {
            if inbox.isSearching {
                ForEach(inbox.search.value) { r in ConversationRow(c: r.conversation, snippet: r.snippet).tag(r.conversation.id) }
            } else {
                ForEach(inbox.list.value) { c in ConversationRow(c: c, snippet: c.snippet).tag(c.id) }
            }
        }
        .overlay { listOverlay }
        .navigationSplitViewColumnWidth(min: 260, ideal: 320)
        .toolbar {
            ToolbarItem {
                Button { Task { await inbox.syncAndRefresh() } } label: { Label("Sync", systemImage: "arrow.clockwise") }
                    .disabled(inbox.action.state == .loading)
            }
        }
        .safeAreaInset(edge: .bottom) {
            if case .failed(let m) = inbox.action.state { Text("Sync failed: \(m)").font(.caption).foregroundStyle(.red).padding(6) }
        }
    }

    @ViewBuilder var listOverlay: some View {
        let state: Slot<Int>.State = inbox.isSearching ? inbox.search.state.erased : inbox.list.state.erased
        if case .failed(let m) = state {
            ContentUnavailableView("Inbox unavailable", systemImage: "wifi.exclamationmark", description: Text(m))
        } else if inbox.isSearching && inbox.search.value.isEmpty && state == .idle {
            ContentUnavailableView.search(text: inbox.query)
        } else if !inbox.isSearching && inbox.list.value.isEmpty && state == .idle {
            ContentUnavailableView("No conversations yet", systemImage: "tray", description: Text("Add a mailbox under Accounts, or press Sync."))
        }
    }

    @ViewBuilder var detail: some View {
        if let id = selection {
            ThreadView(slot: inbox.thread).task(id: id) { await inbox.open(id) }
        } else {
            ContentUnavailableView("Select a conversation", systemImage: "envelope")
        }
    }
}

public struct ConversationRow: View {
    let c: Conversation
    let snippet: String
    public init(c: Conversation, snippet: String) { self.c = c; self.snippet = snippet }

    public var body: some View {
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

public struct ThreadView: View {
    let slot: Slot<[Message]>
    public init(slot: Slot<[Message]>) { self.slot = slot }

    public var body: some View {
        Group {
            if case .failed(let m) = slot.state {
                ContentUnavailableView("Conversation unavailable", systemImage: "exclamationmark.triangle", description: Text(m))
            } else {
                ScrollView {
                    LazyVStack(alignment: .leading, spacing: 18) {
                        ForEach(slot.value) { m in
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
            }
        }
        .navigationTitle(slot.value.first?.subject ?? "")
    }
}

public struct AccountsView: View {
    @Bindable var model: AccountsModel
    let onChanged: () -> Void
    @State private var name = ""
    @State private var server = ""
    @State private var security = "tls"
    @State private var user = ""
    @State private var password = ""

    public init(model: AccountsModel, onChanged: @escaping () -> Void) { self.model = model; self.onChanged = onChanged }

    public var body: some View {
        Form {
            Section("Mailboxes") {
                if model.accounts.value.isEmpty { Text("No mailbox yet.").foregroundStyle(.secondary) }
                ForEach(model.accounts.value) { a in
                    VStack(alignment: .leading) {
                        HStack {
                            Text(a.name).font(.headline)
                            Spacer()
                            Button("Remove", role: .destructive) { Task { await model.remove(a.id); onChanged() } }
                        }
                        Text("\(a.user) on \(a.addr)").font(.caption).foregroundStyle(.secondary)
                        if !a.lastError.isEmpty { Text(a.lastError).font(.caption).foregroundStyle(.red) }
                        if a.capabilities.readOnly { Text("Read only").font(.caption2).foregroundStyle(.secondary) }
                    }
                }
                if case .failed(let m) = model.accounts.state { Text(m).foregroundStyle(.red) }
            }
            Section("Add a mailbox") {
                TextField("Name", text: $name, prompt: Text("Personal"))
                TextField("IMAP server", text: $server, prompt: Text("imap.example.org:993"))
                Picker("Security", selection: $security) {
                    Text("TLS").tag("tls"); Text("STARTTLS").tag("starttls"); Text("None (local only)").tag("none")
                }
                TextField("User name", text: $user)
                SecureField("Password", text: $password)
                if case .failed(let m) = model.adding.state { Text(m).foregroundStyle(.red) }
                Button("Add and read mail") {
                    Task {
                        if await model.add(name: name, server: server, security: security, user: user, password: password) {
                            password = ""; name = ""; server = ""; user = ""
                            onChanged()
                        }
                    }
                }
                .disabled(name.isEmpty || server.isEmpty || user.isEmpty || password.isEmpty || model.adding.state == .loading)
            }
        }
        .formStyle(.grouped)
        .navigationTitle("Accounts")
    }
}

extension Slot.State {
    var erased: Slot<Int>.State {
        switch self { case .idle: .idle; case .loading: .loading; case .failed(let m): .failed(m) }
    }
}
