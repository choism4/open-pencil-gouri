import AppKit
import Foundation

@main
struct SFSymbolsRendererCLI {
  static func main() {
    guard #available(macOS 14, *) else {
      print("{}")
      return
    }
    let data = FileHandle.standardInput.readDataToEndOfFile()
    guard let request = try? JSONDecoder().decode(RenderRequest.self, from: data) else {
      print("{}")
      return
    }
    MainActor.assumeIsolated {
      _ = NSApplication.shared
      var out: [String: Icon] = [:]
      for name in request.names {
        if let rendered = icon(name, request) {
          out[name] = rendered
        }
      }
      if let encoded = try? JSONEncoder().encode(out),
         let text = String(data: encoded, encoding: .utf8)
      {
        print(text)
      } else {
        print("{}")
      }
    }
  }
}
