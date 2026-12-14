class Iterion < Formula
  desc "Build, run and orchestrate agentic AI workflows, from readable .bot files"
  homepage "https://github.com/iterion-cloud/iterion"
  version "7.56.2"
  license "MIT"

  on_macos do
    on_arm do
      url "https://github.com/iterion-cloud/iterion/releases/download/v#{version}/iterion-darwin-arm64"
      sha256 "f09fafb113a59ceb54bbc817d81a15aafc1a39c1910fc23d1ab17c8309fa0e8a"
    end
    on_intel do
      url "https://github.com/iterion-cloud/iterion/releases/download/v#{version}/iterion-darwin-amd64"
      sha256 "4434cc9d5336c2cb134586315df03084758ea1657be382d47cb2a227046a0b76"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/iterion-cloud/iterion/releases/download/v#{version}/iterion-linux-arm64"
      sha256 "d538447046b4d636a76db2e5639a3254e089e4c4a5a789a312ff67773d9c2111"
    end
    on_intel do
      url "https://github.com/iterion-cloud/iterion/releases/download/v#{version}/iterion-linux-amd64"
      sha256 "a2307c93c7b613088a01058c46ed60bf4c898970b7639f3d73c93e7cb5da94c2"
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
