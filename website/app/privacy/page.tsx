import type { Metadata } from "next";

export const metadata: Metadata = {
  title: "Privacy Policy",
  description:
    "How Multi-Agent Reviewer separates customer AWS execution from website account, licensing, billing, and installation metadata.",
};

export default function Privacy() {
  return (
    <section className="setup legal-document">
      <a className="back" href="/">
        ← Back to home
      </a>
      <h1>Privacy Policy</h1>
      <p className="lead">
        Multi-Agent Reviewer is designed so your source code, pull requests, and
        review runs remain in your own AWS account and flow directly to your
        connected AI providers.
      </p>
      <p className="legal-meta">
        Effective date: November 28, 2026 · Operated by Conn Castle Studios
      </p>

      <div className="notice">
        <strong>Summary of the boundary</strong>
        <p>
          MAR’s website and licensing service handle website authentication,
          selected licensed GitHub profiles, installation setup and display
          metadata, billing records, and contact requests. Your repository code,
          pull request diffs, GitHub App keys, and AI provider credentials stay
          in your AWS installation.
        </p>
      </div>

      <nav className="legal-toc" aria-label="On this page">
        <p className="legal-toc-heading">Contents</p>
        <ol>
          <li>
            <a href="#privacy-who-we-are">Who operates MAR</a>
          </li>
          <li>
            <a href="#privacy-boundary">
              What stays in your AWS account and what goes to AI providers
            </a>
          </li>
          <li>
            <a href="#privacy-collected">Information we collect and store</a>
          </li>
          <li>
            <a href="#privacy-cookies">
              Cookies, storage, and similar technologies
            </a>
          </li>
          <li>
            <a href="#privacy-sharing">Service providers and data sharing</a>
          </li>
          <li>
            <a href="#privacy-retention">
              Retention, your choices, and deletion
            </a>
          </li>
        </ol>
      </nav>

      <section aria-labelledby="privacy-who-we-are">
        <h2 id="privacy-who-we-are">1. Who operates MAR</h2>
        <p>
          Multi-Agent Reviewer (“MAR”, “we”, “us”) is provided by Conn Castle
          Studios at{" "}
          <a href="https://multiagentreviewer.com">multiagentreviewer.com</a>.
          This Privacy Policy explains what information the MAR website and
          licensing service collect, use, and store, and what remains outside
          our systems.
        </p>
        <p>
          For privacy questions or data requests, reach us through the{" "}
          <a href="/contact">contact form</a> (choose Topic: Privacy).
        </p>
      </section>

      <section aria-labelledby="privacy-boundary">
        <h2 id="privacy-boundary">
          2. What stays in your AWS account and what goes to AI providers
        </h2>
        <p>MAR’s website and licensing backend never collect or store:</p>
        <ul>
          <li>
            Source code, repository names or lists, branch names, or commit
            hashes.
          </li>
          <li>
            Pull request titles, descriptions, diffs, comments, or pull request
            numbers.
          </li>
          <li>
            Review findings, diagnostic logs, or execution artifacts generated
            in your AWS account.
          </li>
          <li>GitHub organization member rosters or team lists.</li>
          <li>
            Your AWS credentials, IAM role secrets, GitHub App private keys, or
            AI provider API keys and subscriptions.
          </li>
        </ul>
        <p>
          Your AWS installation sends code and review context directly to the
          third-party AI providers you choose to connect (such as Codex, Claude,
          Antigravity, Grok, and Muse). That processing occurs under your own
          provider accounts and each provider’s privacy policy and terms.
        </p>
      </section>

      <section aria-labelledby="privacy-collected">
        <h2 id="privacy-collected">3. Information we collect and store</h2>

        <h3>Website account and authentication</h3>
        <p>
          When you sign in to manage your MAR account, our authentication
          provider (Clerk) supplies and we associate your Clerk user identifier,
          display name or username, and primary email address with your MAR
          account record.
        </p>

        <h3>Selected licensed GitHub profiles</h3>
        <p>
          When you look up and select GitHub accounts for commercial licensing,
          we query GitHub’s public user API and store each selected account’s
          numeric GitHub ID, GitHub username (login), and public profile name or
          public email address if published on GitHub.
        </p>

        <h3>Installation, setup, and licensing metadata</h3>
        <p>
          When you create, link, or run an installation, MAR stores operational
          metadata needed to deliver releases, issue installation API keys, and
          enforce licensing:
        </p>
        <ul>
          <li>
            An opaque installation identifier, your commercial or non-commercial
            use declaration, installation link status, and any optional label
            you provide.
          </li>
          <li>
            Your selected setup administrator’s numeric GitHub ID and username,
            destination 12-digit AWS account ID, and AWS region.
          </li>
          <li>
            After GitHub App installation, the installed GitHub account’s
            numeric ID, username (login), and account type (User or
            Organization), plus your installation’s public dashboard and
            lifecycle URLs.
          </li>
          <li>
            Installed and available MAR release versions, last check timestamps,
            release download ledger entries (account, installation, release
            version, and request timestamp), and short-lived download or renewal
            grants.
          </li>
          <li>
            Bounded setup progress stages and timestamps, along with an opaque
            client-encrypted setup handoff envelope that MAR cannot decrypt.
          </li>
          <li>
            Installation API key identifiers and hashes managed through Clerk,
            including a temporary KMS-encrypted key payload that is deleted
            after your AWS installation claims it or upon expiration.
          </li>
          <li>
            Commercial trial start and end timestamps (shared across commercial
            installations on the same MAR account).
          </li>
        </ul>

        <h3>Billing and payment metadata</h3>
        <p>
          Paid commercial subscriptions are processed by Stripe. MAR stores a
          derived billing projection including Stripe customer, subscription,
          subscription schedule, and invoice identifiers, subscription status,
          paid seat capacity, scheduled renewal quantity, billing period dates,
          and cancellation status. Payment card numbers and bank details are
          collected and held directly by Stripe, not MAR.
        </p>

        <h3>Contact form submissions</h3>
        <p>
          When you submit the <a href="/contact">contact form</a>, we collect
          your name, email address, topic, and message and forward them via
          Amazon SES so our team can respond. We also store short-lived SHA-256
          hashed rate-limit counters to prevent abuse.
        </p>

        <h3>Network, operational, and security metadata</h3>
        <p>
          Like standard web services, our CDN and application servers process
          request IP addresses, user agents, and timestamps in operational logs.
          Periodic licensing checks from your AWS installation show when an
          installation is active, without repository or pull request identity.
          Rate-limit records store SHA-256 hashes of IP addresses or account
          identifiers with automatic expiration.
        </p>
      </section>

      <section aria-labelledby="privacy-cookies">
        <h2 id="privacy-cookies">
          4. Cookies, storage, and similar technologies
        </h2>
        <p>
          MAR and its service providers may use cookies, pixels, local storage,
          and similar technologies for site functionality, authentication,
          analytics, session diagnostics, surveys, attribution, marketing, and
          advertising measurement. These technologies may collect information
          such as page views, interactions, referrers, campaign parameters and
          ad click identifiers, device or browser data, approximate location,
          and IP addresses. MAR does not respond to browser Do Not Track
          signals.
        </p>
      </section>

      <section aria-labelledby="privacy-sharing">
        <h2 id="privacy-sharing">5. Service providers and data sharing</h2>
        <p>
          We do not sell your personal information. We may share information
          with infrastructure, analytics, marketing, and other service providers
          that support our website and services, including:
        </p>
        <ul>
          <li>
            <strong>Clerk</strong> — website user authentication and
            installation API key verification.
          </li>
          <li>
            <strong>Stripe</strong> — commercial checkout, invoicing, payment
            processing, and billing portal management.
          </li>
          <li>
            <strong>Amazon Web Services (AWS)</strong> — website hosting,
            encrypted storage (DynamoDB and KMS), and email delivery (SES).
          </li>
          <li>
            <strong>GitHub</strong> — public profile lookups for GitHub
            usernames you explicitly enter.
          </li>
          <li>
            <strong>Analytics, marketing, and advertising providers</strong> —
            website analytics, diagnostics, surveys, attribution, and
            advertising or marketing measurement.
          </li>
        </ul>
      </section>

      <section aria-labelledby="privacy-retention">
        <h2 id="privacy-retention">6. Retention, your choices, and deletion</h2>
        <p>
          We retain account, installation, download, and billing records while
          your MAR account is active and as needed for security, abuse
          prevention, tax, and accounting obligations. Temporary setup progress,
          download grants, encrypted pairing payloads, and rate-limit counters
          expire automatically. Analytics, attribution, and marketing data is
          retained as needed for business, product, and measurement purposes.
        </p>
        <p>
          You can remove selected licensed GitHub accounts, disconnect
          installations, or cancel your commercial subscription in your{" "}
          <a href="/account">MAR account</a>. Uninstalling MAR from your AWS
          account is controlled by you inside AWS. To request access to or
          deletion of your website account data, use the{" "}
          <a href="/contact">contact form</a>.
        </p>
        <p>
          Commercial and software license rules are described in our{" "}
          <a href="/terms">Terms of Service</a>.
        </p>
      </section>
    </section>
  );
}
