class Iterion < Formula
  desc "Build, run and orchestrate agentic AI workflows, from readable .bot files"
  homepage "https://github.com/iterion-cloud/iterion"
  version "7.56.3"
  license "MIT"

  on_macos do
    on_arm do
      url "https://github.com/iterion-cloud/iterion/releases/download/v#{version}/iterion-darwin-arm64"
      sha256 "74da0c961286a0398d0694f09037aa96eb6583c8b204132a8aec36d19db3dc66"
    end
    on_intel do
      url "https://github.com/iterion-cloud/iterion/releases/download/v#{version}/iterion-darwin-amd64"
      sha256 "be411f65a1a9228d68a3aaabce269974ea6e6e73cf35a92abb0fc629747f94b2"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/iterion-cloud/iterion/releases/download/v#{version}/iterion-linux-arm64"
      sha256 "ff77932d9e8a8e544c599078d2a16ce7a84f88c8f6d69840231f5cff895fb62a"
    end
    on_intel do
      url "https://github.com/iterion-cloud/iterion/releases/download/v#{version}/iterion-linux-amd64"
      sha256 "3a628844371f73c9569fed132d70f919d79bb44a663650cd6837e13ab72fc09f"
    end
  end

  def install
    bin.install Dir["iterion-*"].first => "iterion"
  end

  test do
    assert_match version.to_s, shell_output("#{bin}/iterion version")
  end

  livecheck do
    url :stable
    strategy :github_latest
  end
end
