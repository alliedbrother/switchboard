import SwiftUI
import SwitchboardKit
import SwitchboardUI

struct SwitchboardApp: App {
    @State private var session = Session.fromLaunchArguments(CommandLine.arguments)

    var body: some Scene {
        WindowGroup("Switchboard") {
            RootView(session: session).frame(minWidth: 820, minHeight: 520)
        }
    }
}
