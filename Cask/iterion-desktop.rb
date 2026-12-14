cask "iterion-desktop" do
  version "7.56.1"
  sha256 "140e3fc0f20124e1c70711cc8f9293fc6c214d4616c8bc77bb686eec2f0b69d4"

  url "https://github.com/iterion-cloud/iterion/releases/download/v#{version}/iterion-desktop-darwin-universal.zip"
  name "Iterion Desktop"
  desc "Build, run and orchestrate agentic AI workflows — desktop app"
  homepage "https://github.com/iterion-cloud/iterion"

  livecheck do
    url :url
    strategy :github_latest
  end

  app "Iterion.app"

  zap trash: [
    "~/Library/Application Support/Iterion",
    "~/Library/Caches/Iterion",
    "~/Library/Logs/Iterion",
    "~/Library/Preferences/com.iterion.Iterion.plist",
    "~/Library/Saved Application State/com.iterion.Iterion.savedState",
  ]
end
