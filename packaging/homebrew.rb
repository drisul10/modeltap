class Modeltap < Formula
  desc "One local API in front of the AI command-line tools that you have signed in to"
  homepage "https://github.com/@OWNER@/modeltap"
  version "@VERSION@"
  license "MIT"

  on_macos do
    on_arm do
      url "https://github.com/@OWNER@/modeltap/releases/download/v@VERSION@/modeltap_@VERSION@_darwin_arm64.tar.gz"
      sha256 "@darwin_arm64@"
    end
    on_intel do
      url "https://github.com/@OWNER@/modeltap/releases/download/v@VERSION@/modeltap_@VERSION@_darwin_amd64.tar.gz"
      sha256 "@darwin_amd64@"
    end
  end

  on_linux do
    on_arm do
      url "https://github.com/@OWNER@/modeltap/releases/download/v@VERSION@/modeltap_@VERSION@_linux_arm64.tar.gz"
      sha256 "@linux_arm64@"
    end
    on_intel do
      url "https://github.com/@OWNER@/modeltap/releases/download/v@VERSION@/modeltap_@VERSION@_linux_amd64.tar.gz"
      sha256 "@linux_amd64@"
    end
  end

  def install
    bin.install "modeltap"
  end

  def caveats
    "Run `modeltap` to set it up. After an upgrade, run it again to restart the service."
  end

  test do
    assert_match version.to_s, shell_output("#{bin}/modeltap version")
  end
end
