export default function Footer({
  installation = false,
}: {
  installation?: boolean;
}) {
  if (installation)
    return (
      <footer className="installation-footer">
        <div>
          <span>Multi-Agent Reviewer</span>
          <span>Your installation runs in your AWS account.</span>
          <nav className="installation-legal-links" aria-label="Legal">
            <a href="/privacy">Privacy Policy</a>
            <a href="/terms">Terms of Service</a>
          </nav>
        </div>
      </footer>
    );
  return (
    <footer className="site-footer">
      <div className="footer-main">
        <div className="footer-brand">
          <a
            className="footer-studio-mark"
            href="https://conncastlestudios.com"
            target="_blank"
            rel="noopener noreferrer"
          >
            <img
              src="/conn-castle-logo.svg"
              alt="Conn Castle Studios"
              width="900"
              height="556"
            />
          </a>
          <p className="footer-summary">
            Brought to you by Conn Castle Studios. Where innovation meets
            creativity in every product.
          </p>
        </div>
        <nav className="footer-navigation" aria-label="Footer">
          <a href="/contact">Contact</a>
        </nav>
      </div>
      <div className="footer-meta">
        <p>
          © <span id="copyright-year">2026</span> Conn Castle Studios. All
          rights reserved.
        </p>
        <nav className="footer-legal-links" aria-label="Legal">
          <a href="/privacy">Privacy Policy</a>
          <a href="/terms">Terms of Service</a>
        </nav>
        <a
          className="github-link"
          href="https://github.com/conn-castle/multi-agent-reviewer"
          target="_blank"
          rel="noopener noreferrer"
          aria-label="Multi-Agent Reviewer on GitHub"
          title="View source on GitHub"
        >
          <img src="/github.svg" alt="" aria-hidden="true" />
        </a>
      </div>
    </footer>
  );
}
