class Auditlog < Formula
  desc "CLI and web viewer for SAP BTP Audit Log Service"
  homepage "https://github.com/franchialan/kyma-audit-log"
  url "https://github.com/franchialan/kyma-audit-log.git", tag: "v1.0.0"
  license "Apache-2.0"
  head "https://github.com/franchialan/kyma-audit-log.git", branch: "main"

  depends_on "go" => :build

  def install
    ldflags = %W[
      -s -w
      -X main.version=#{version}
      -X main.commit=HEAD
      -X main.date=#{time.iso8601}
    ]
    system "go", "build", *std_go_args(ldflags:)
  end

  test do
    assert_match "auditlog", shell_output("#{bin}/auditlog --help")
    assert_match version.to_s, shell_output("#{bin}/auditlog --version")
  end
end
