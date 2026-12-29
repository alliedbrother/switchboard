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

public struct MainView: View {
    let session: Session
    @Bindable var screen: MainScreen
    var inbox: InboxModel { screen.inbox }
    var accounts: AccountsModel { screen.accounts }

    public init(session: Session, inbox: InboxModel, accounts: AccountsModel, selection: String? = nil) {
        self.session = session
        screen = MainScreen(inbox: inbox, accounts: accounts, selection: selection)
    }

    public init(session: Session, screen: MainScreen) { self.session = session; self.screen = screen }

    public var body: some View {
        @Bindable var inbox = screen.inbox
        Group {
            if screen.showsAccounts {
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
            if gone { session.forget(notice: "The hub no longer accepts this Mac. Pair again to continue.", hubRefused: true) }
        }
    }

    var sidebarList: some View {
        List(selection: $screen.sidebar) {
            Section("Mail") {
                Label("All mail", systemImage: "tray.full").tag(Sidebar.all)
                ForEach(accounts.accounts.value) { a in
                    Label(a.name, systemImage: "envelope").tag(Sidebar.account(a.id))
                }
            }
            Section { Label("Accounts…", systemImage: "gearshape").tag(Sidebar.manage) }
        }
        .navigationSplitViewColumnWidth(min: 170, ideal: 190)
        .onChange(of: screen.sidebar) { _, new in
            if let new { Task { await screen.choose(new) } }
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
        List(selection: $screen.selection) {
            if inbox.isSearching {
                ForEach(inbox.shownSearch.value) { r in ConversationRow(c: r.conversation, snippet: r.snippet).tag(r.conversation.id) }
            } else {
                ForEach(inbox.shownList.value) { c in ConversationRow(c: c, snippet: c.snippet).tag(c.id) }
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
        if inbox.isSearching {
            let r = inbox.shownSearch
            if case .failed(let m) = r.state {
                ContentUnavailableView("Search unavailable", systemImage: "wifi.exclamationmark", description: Text(m))
            } else if r.isPending {
                ProgressView().accessibilityLabel("Searching")
            } else if r.value.isEmpty {
                ContentUnavailableView.search(text: inbox.query)
            }
        } else {
            let r = inbox.shownList
            if case .failed(let m) = r.state {
                ContentUnavailableView("Inbox unavailable", systemImage: "wifi.exclamationmark", description: Text(m))
            } else if r.isPending {
                ProgressView().accessibilityLabel("Loading conversations")
            } else if r.value.isEmpty {
                ContentUnavailableView("No conversations yet", systemImage: "tray", description: Text("Add a mailbox under Accounts, or press Sync."))
            }
        }
    }

    @ViewBuilder var detail: some View {
        if let id = screen.selection {
            ThreadView(thread: inbox.shownThread(id)).task(id: id) { await inbox.open(id) }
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
    let thread: Shown<[Message]>
    public init(thread: Shown<[Message]>) { self.thread = thread }

    public var body: some View {
        Group {
            if case .failed(let m) = thread.state {
                ContentUnavailableView("Conversation unavailable", systemImage: "exclamationmark.triangle", description: Text(m))
            } else if thread.isPending {
                ProgressView().accessibilityLabel("Loading conversation")
            } else {
                ScrollView {
                    LazyVStack(alignment: .leading, spacing: 18) {
                        ForEach(thread.value) { m in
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
        .navigationTitle(thread.value.first?.subject ?? "")
    }
}

public struct AccountsView: View {
    @Bindable var model: AccountsModel
    @Bindable var form: AddMailboxForm
    let onChanged: () -> Void

    public init(model: AccountsModel, form: AddMailboxForm = AddMailboxForm(), onChanged: @escaping () -> Void) {
        self.model = model; self.form = form; self.onChanged = onChanged
    }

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
                TextField("Name", text: $form.name, prompt: Text("Personal"))
                TextField("IMAP server", text: $form.server, prompt: Text("imap.example.org:993"))
                Picker("Security", selection: $form.security) {
                    Text("TLS").tag("tls"); Text("STARTTLS").tag("starttls"); Text("None (local only)").tag("none")
                }
                TextField("User name", text: $form.user)
                SecureField("Password", text: $form.password)
                if let m = form.rejection(model) { Text(m).foregroundStyle(.red) }
                Button("Add and read mail") {
                    Task { if await form.submit(to: model) { onChanged() } }
                }
                .disabled(!form.canSubmit(model))
            }
        }
        .formStyle(.grouped)
        .navigationTitle("Accounts")
    }
}
