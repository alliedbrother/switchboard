import AppKit
import SwiftUI
import Testing
@testable import SwitchboardKit
@testable import SwitchboardUI

// Intent (finding "screen-layer-not-in-ci"): the screen layer, not only the models under it, is driven the
// way a person drives it: Accounts from the sidebar, a mailbox submitted from the form with a visible
// rejection and then a success, a conversation opened, a word searched. The hub and mail server are the
// disposable testhub; the view is hosted in a window so its bindings are exercised too.

@MainActor @Suite(.serialized) struct ScreenTests {
    func host<V: View>(_ view: V, size: CGSize = CGSize(width: 900, height: 700)) async throws -> (NSWindow, NSHostingView<V>) {
        let app = NSApplication.shared
        app.setActivationPolicy(.accessory)
        let host = NSHostingView(rootView: view)
        let window = NSWindow(contentRect: NSRect(origin: .zero, size: size), styleMask: [.titled], backing: .buffered, defer: false)
        window.contentView = host
        window.orderFrontRegardless()
        host.layoutSubtreeIfNeeded()
        try await Task.sleep(for: .milliseconds(300))
        return (window, host)
    }

    func fields(_ v: NSView) -> [NSTextField] {
        (v as? NSTextField).map { $0.isEditable ? [$0] : [] }.map { $0 } ?? v.subviews.flatMap(fields)
    }

    @Test func typingInTheFormFieldsFillsTheFormAndTheFormFillsTheFields() async throws {
        let model = AccountsModel(service: FakeService())
        let form = AddMailboxForm()
        let (window, host) = try await host(AccountsView(model: model, form: form, onChanged: {}))
        let boxes = fields(host)
        #expect(boxes.count == 4, "name, server, user and password")
        form.name = "Personal"
        host.layoutSubtreeIfNeeded()
        try await Task.sleep(for: .milliseconds(200))
        #expect(boxes.first?.stringValue == "Personal", "model to view")
        window.makeFirstResponder(boxes[1])
        let editor = try #require(boxes[1].currentEditor(), "the field took focus")
        editor.insertText("imap.example.org:993")
        NotificationCenter.default.post(name: NSControl.textDidChangeNotification, object: boxes[1], userInfo: ["NSFieldEditor": editor])
        try await Task.sleep(for: .milliseconds(200))
        #expect(form.server == "imap.example.org:993", "view to model")
    }

    @Test func accountsMailboxRejectionThenSuccessThenInboxThreadAndSearch() async throws {
        let hub = try TestHub()
        defer { hub.stop() }
        let session = Session(store: MemoryCredentialStore(), deviceName: "Screen Mac")
        await session.pair(qrImage: try Data(contentsOf: URL(fileURLWithPath: hub.info.pairingQrPng)))
        let inbox = try #require(session.inbox), accounts = try #require(session.accounts)
        let screen = MainScreen(inbox: inbox, accounts: accounts)
        let form = AddMailboxForm()
        let (_, mainHost) = try await host(MainView(session: session, screen: screen))

        // The sidebar's Accounts entry swaps the middle and right panes for the accounts page.
        #expect(!screen.showsAccounts)
        await screen.choose(.manage)
        #expect(screen.showsAccounts)

        // An incomplete form cannot be sent; a wrong password is rejected on the form and nothing is added.
        form.name = "Disposable"; form.server = hub.info.imapAddr; form.security = "none"; form.user = hub.info.imapUser
        #expect(!form.canSubmit(accounts))
        form.password = "wrong"
        #expect(form.canSubmit(accounts))
        #expect(await form.submit(to: accounts) == false)
        #expect(form.rejection(accounts)?.contains("user name or password") == true)
        #expect(accounts.accounts.value.isEmpty)
        #expect(form.name == "Disposable", "what was typed stays, so it can be corrected")

        // Corrected, the mailbox is added, the rejection goes away and the form empties.
        form.password = hub.info.imapPassword
        #expect(await form.submit(to: accounts))
        #expect(form.rejection(accounts) == nil)
        #expect(accounts.accounts.value.map(\.name) == ["Disposable"])
        #expect(form.name.isEmpty && form.password.isEmpty)

        // Back to All mail: the conversations, then a thread opened, then a word searched.
        await screen.choose(.all)
        #expect(!screen.showsAccounts)
        #expect(inbox.shownList.value.count == 4)
        let lease = try #require(inbox.shownList.value.first { $0.subject.hasPrefix("Lease") })
        await screen.select(lease.id)
        #expect(screen.thread?.value.count == 3)
        await screen.search("quokka")
        #expect(inbox.shownSearch.value.count == 1)
        #expect(inbox.shownSearch.value.first?.snippet.contains("[quokka]") == true)
        await screen.search("zzzznothing")
        #expect(inbox.shownSearch.value.isEmpty && !inbox.shownSearch.isPending, "a word nobody wrote finds nothing")

        // The window still draws something after all of that.
        mainHost.layoutSubtreeIfNeeded()
        #expect(mainHost.subviews.isEmpty == false)
    }

    @Test func choosingAMailboxClearsTheOpenConversationAndShowsOnlyItsMail() async throws {
        let cs = try decode(ConversationList.self, "conversations").conversations
        let ms = try decode(MessageList.self, "messages").messages
        let svc = FakeService(convs: { acct in acct == "a1" ? [cs[0]] : cs }, msgs: { _ in ms })
        let screen = MainScreen(inbox: InboxModel(service: svc), accounts: AccountsModel(service: svc))
        await screen.choose(.all)
        await screen.select(cs[1].id)
        #expect(screen.thread?.value.isEmpty == false)
        await screen.choose(.account("a1"))
        #expect(screen.selection == nil && screen.thread == nil)
        #expect(screen.inbox.shownList.value.map(\.id) == [cs[0].id])
    }

    // Intent (finding "mac-view-results-keyed-by-selection"): the sidebar list sets its selection through the
    // binding the view uses; the filter, the visible list and the open thread change in that same step, not
    // after an asynchronous reload.
    @Test func aSidebarClickThroughTheViewBindingChangesFilterListAndThreadAtOnce() async throws {
        let cs = try decode(ConversationList.self, "conversations").conversations
        let ms = try decode(MessageList.self, "messages").messages
        let svc = FakeService(convs: { acct in acct == "a1" ? [cs[0]] : cs }, msgs: { _ in ms })
        let screen = MainScreen(inbox: InboxModel(service: svc), accounts: AccountsModel(service: svc))
        await screen.choose(.all)
        await screen.select(cs[1].id)
        #expect(screen.thread?.value.isEmpty == false)

        screen.sidebarBinding.wrappedValue = .account("a1")
        // No await has happened: nothing of All mail may be shown under the new entry.
        #expect(screen.sidebar == .account("a1"))
        #expect(screen.inbox.accountFilter == "a1")
        #expect(screen.selection == nil && screen.thread == nil)
        #expect(screen.inbox.shownList.value.isEmpty, "the old mailbox's rows are not shown for the new entry")
        #expect(screen.inbox.shownList.isPending)

        try await Task.sleep(for: .milliseconds(300))
        #expect(screen.inbox.shownList.value.map(\.id) == [cs[0].id])
    }
}
