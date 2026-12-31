import Foundation
import Observation
import SwiftUI
import SwitchboardKit

public enum Sidebar: Hashable { case all, account(String), manage }

/// What the main window has chosen: the sidebar entry, the open conversation and the search query. The views
/// bind to it and every action goes through it, so the screen test drives the same code a click does.
@MainActor @Observable
public final class MainScreen {
    public var sidebar: Sidebar? = .all
    public var selection: String?
    public let inbox: InboxModel
    public let accounts: AccountsModel
    /// The mailbox reload the last sidebar click started; a test awaits it rather than sleeping for it.
    public private(set) var reload: Task<Void, Never>?

    public init(inbox: InboxModel, accounts: AccountsModel, selection: String? = nil) {
        self.inbox = inbox
        self.accounts = accounts
        self.selection = selection
    }

    public var showsAccounts: Bool { sidebar == .manage }

    /// Applies a sidebar choice at once: the entry, the mailbox filter and the cleared conversation change
    /// together, before any reload, so no frame pairs the new entry with the old mailbox's mail or thread.
    /// Returns whether a mailbox list needs reloading.
    @discardableResult
    public func pick(_ entry: Sidebar?) -> Bool {
        sidebar = entry
        switch entry {
        case .account(let id)?: inbox.accountFilter = id
        case .all?: inbox.accountFilter = nil
        case .manage?, nil: return false
        }
        selection = nil
        return true
    }

    /// The sidebar list's selection. Its setter is the synchronous path the list takes on a click.
    public var sidebarBinding: Binding<Sidebar?> {
        Binding(get: { self.sidebar }, set: { [self] new in
            if pick(new) { reload = Task { await inbox.refresh() } }
        })
    }

    /// Picks a mailbox or the Accounts page and waits for the reload.
    public func choose(_ entry: Sidebar) async {
        if pick(entry) { await inbox.refresh() }
    }

    /// Opens a conversation in the right pane.
    public func select(_ id: String) async {
        selection = id
        await inbox.open(id)
    }

    public func search(_ query: String) async {
        inbox.query = query
        await inbox.runSearch()
    }

    /// What the thread pane shows now; nothing from another conversation.
    public var thread: Shown<[Message]>? { selection.map { inbox.shownThread($0) } }
}

/// The "Add a mailbox" form.
@MainActor @Observable
public final class AddMailboxForm {
    public var name = ""
    public var server = ""
    public var security = "tls"
    public var user = ""
    public var password = ""

    public init() {}

    public func canSubmit(_ model: AccountsModel) -> Bool {
        !(name.isEmpty || server.isEmpty || user.isEmpty || password.isEmpty) && model.adding.state != .loading
    }

    /// The rejection the form shows under its fields, if the last attempt failed.
    public func rejection(_ model: AccountsModel) -> String? {
        if case .failed(let m) = model.adding.state { return m }
        return nil
    }

    /// Sends the form. A success clears it; a failure leaves what was typed, so it can be corrected.
    @discardableResult
    public func submit(to model: AccountsModel) async -> Bool {
        guard canSubmit(model) else { return false }
        let ok = await model.add(name: name, server: server, security: security, user: user, password: password)
        if ok { password = ""; name = ""; server = ""; user = "" }
        return ok
    }
}
