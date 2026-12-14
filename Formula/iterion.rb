class Iterion < Formula
  desc "Build, run and orchestrate agentic AI workflows, from readable .bot files"
  homepage "https://github.com/iterion-cloud/iterion"
  version "7.56.1"
  license "MIT"

  on_macos do
    on_arm do
      url "https://github.com/iterion-cloud/iterion/releases/download/v#{version}/iterion-darwin-arm64"
      sha256 "9b6a4ab25e11b68e3faaec7b935a2211d5612fc7bfa57c8a36328c466be70dd9"
    end
    on_intel do
      url "https://github.com/iterion-cloud/iterion/releases/download/v#{version}/iterion-darwin-amd64"
      sha256 "f3242f8af3b82fc8ad7ae4facf7d476d3236caf06a6bfa92b8dad3096a073cac"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/iterion-cloud/iterion/releases/download/v#{version}/iterion-linux-arm64"
      sha256 "e5b26257514eceddfc15347f113c1dbdb10649623c526e1559d6c306234dd245"
    end
    on_intel do
      url "https://github.com/iterion-cloud/iterion/releases/download/v#{version}/iterion-linux-amd64"
      sha256 "483d80d0f38e66be5202ff4645be5c91e23eca332502a746099f1ff196c6b67f"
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
