import ReviewExample from "../components/ReviewExample";
import ReviewIllustration from "../components/ReviewIllustration";

export default function Home() {
  return (
    <section id="home">
      <div className="hero">
        <div className="hero-copy">
          <h1 tabIndex={-1}>
            <span className="headline-thought">
              Easy multi-agent PR review.
            </span>{" "}
            <span className="headline-thought">
              Using <em>your</em> subscriptions.
            </span>
          </h1>
          <p className="lead">
            Put Codex, Claude, Antigravity, Grok, and Muse to work on your pull
            requests. Each reviews your code independently; MAR consolidates
            their findings into one review in GitHub.
          </p>
          <div className="actions">
            <a className="button" href="/get-started">
              <span>Get started</span>
              <svg
                viewBox="0 0 24 24"
                width="18"
                height="18"
                aria-hidden="true"
                fill="none"
                stroke="currentColor"
                strokeWidth="1.8"
                strokeLinecap="round"
                strokeLinejoin="round"
              >
                <path d="M5 12h14m-6-6 6 6-6 6" />
              </svg>
            </a>
            <a className="text-link" href="/docs">
              Read the docs
            </a>
            <a className="text-link" href="/#review">
              See a review ↓
            </a>
          </div>
          <p className="hero-ownership">Runs in your AWS account.</p>
          <p className="quiet-note">
            Free for non-commercial use.
            <br />
            14-day commercial trial. No card required.
          </p>
        </div>
        <ReviewIllustration />
      </div>
      <div className="provider-strip">
        <p>Use the accounts you already have.</p>
        <div className="provider-names" aria-label="Supported reviewers">
          <img
            src="/providers/openai.svg"
            alt="OpenAI Codex"
            className="client-logo-full client-logo--openai"
          />
          <img
            src="/providers/claude.svg"
            alt="Claude"
            className="client-logo-full client-logo--claude"
          />
          <img
            src="/providers/antigravity.svg"
            alt="Antigravity"
            className="client-logo-full client-logo--antigravity"
          />
          <img
            src="/providers/grok.svg"
            alt="Grok"
            className="client-logo-full client-logo--grok"
          />
          <span className="client-logo-full client-logo--muse">
            <img
              src="/providers/muse.webp"
              alt=""
              aria-hidden="true"
              width="512"
              height="512"
            />
            Muse
          </span>
        </div>
      </div>
      <section
        id="how-it-works"
        className="review-flow"
        aria-labelledby="flow-title"
      >
        <div className="section-caption">
          <h2 id="flow-title">From your PR to one review.</h2>
          <span>
            Independent perspectives, brought together where you work.
          </span>
        </div>
        <ol className="flow-steps">
          <li className="flow-step">
            <div className="flow-symbol">
              <img src="/github.svg" alt="" aria-hidden="true" />
            </div>
            <h3>Your pull request</h3>
            <p>One snapshot of the changes you want reviewed.</p>
          </li>
          <li className="flow-step flow-parallel">
            <div
              className="flow-reviewers"
              aria-label="Choose from Codex, Claude, Antigravity, Grok, and Muse"
            >
              <span>Codex</span>
              <span>Claude</span>
              <span>Antigravity</span>
              <span>Grok</span>
              <span>Muse</span>
            </div>
            <h3>Independent reviews</h3>
            <p>Your chosen reviewers work in parallel, on the same code.</p>
          </li>
          <li className="flow-step">
            <div className="flow-symbol">
              <img src="/logo.svg" alt="" aria-hidden="true" />
            </div>
            <h3>Consolidated findings</h3>
            <p>MAR groups overlapping findings and preserves their sources.</p>
          </li>
          <li className="flow-step">
            <div className="flow-symbol">
              <img src="/github.svg" alt="" aria-hidden="true" />
            </div>
            <h3>One GitHub review</h3>
            <p>Read the findings and see which agents contributed.</p>
          </li>
        </ol>
        <p className="flow-note">
          The review workflow runs in your AWS account. Your connected AI
          providers process the code they review.
        </p>
        <div className="native-review">
          <h3>
            Their review tools.
            <br />
            Their improvements.
          </h3>
          <div>
            <p>
              Let the AI labs keep improving their review tools. MAR uses Codex
              and Claude’s native review modes and simply asks the other agents
              for a PR review, without a custom review rubric.
            </p>
            <p>
              As the providers improve their models, your reviews benefit with
              almost no additional work.
            </p>
          </div>
        </div>
      </section>
      <ReviewExample />
      <section
        id="ownership"
        className="ownership"
        aria-labelledby="ownership-title"
      >
        <div
          className="ownership-visual"
          aria-label="Your AWS installation holds repository access, reviewer accounts, and review runs"
        >
          <div className="account-window">
            <div className="account-title">
              <img src="/logo.svg" alt="" />
              <strong>Your AWS account</strong>
            </div>
            <div className="account-row">
              Repository access <span aria-hidden="true">✓</span>
            </div>
            <div className="account-row">
              Reviewer accounts <span aria-hidden="true">✓</span>
            </div>
            <div className="account-row">
              Review runs <span aria-hidden="true">✓</span>
            </div>
          </div>
        </div>
        <div className="ownership-copy">
          <h2 id="ownership-title">
            Runs in your
            <br />
            AWS account.
          </h2>
          <p>
            Install MAR in your AWS account and connect your reviewer
            subscriptions. Repository access and provider credentials stay under
            your control.
          </p>
          <p className="privacy-detail">
            Your connected AI providers process the code they review. MAR’s
            vendor does not receive your repository code or provider
            credentials.
          </p>
          <a
            href="https://github.com/conn-castle/multi-agent-reviewer"
            target="_blank"
            rel="noopener noreferrer"
          >
            Inspect the source ↗
          </a>
        </div>
      </section>
      <section
        id="data-ownership"
        className="data-ownership"
        aria-labelledby="data-ownership-title"
      >
        <div className="data-ownership-header">
          <h2 id="data-ownership-title">Data ownership and privacy</h2>
          <p>
            MAR separates where code runs from the minimal account and licensing
            metadata stored on this website.
          </p>
        </div>
        <div className="data-ownership-grid">
          <article className="data-ownership-card">
            <h3>Stays in your AWS account</h3>
            <p>
              Source code, repository names and lists, pull request diffs and
              comments, GitHub App keys, AI provider credentials, and review
              artifacts stay in your AWS installation.
            </p>
          </article>
          <article className="data-ownership-card">
            <h3>Sent to your AI providers</h3>
            <p>
              Your AWS installation sends code directly to the AI providers you
              connect (Codex, Claude, Antigravity, Grok, and Muse) under your
              own provider accounts and terms.
            </p>
          </article>
          <article className="data-ownership-card">
            <h3>Stored on MAR’s website</h3>
            <p>
              Website sign-in and contact details, selected licensed GitHub
              profiles and IDs, setup administrator IDs, installed GitHub
              account IDs, logins, and types, public dashboard URLs, AWS account
              IDs and regions, commercial trial and Stripe billing state,
              release download records, and request IP and timing metadata.
            </p>
          </article>
        </div>
        <div className="data-ownership-links">
          <a href="/privacy">Read the Privacy Policy</a>
          <a href="/terms">Read the Terms of Service</a>
        </div>
      </section>
      <section className="pricing" id="pricing" aria-labelledby="pricing-title">
        <div className="pricing-title">
          <h2 id="pricing-title">Choose how you use MAR.</h2>
          <p>
            Both plans include the full product and every supported reviewer.
          </p>
        </div>
        <div className="price-grid">
          <article className="price-option">
            <h3>Non-commercial use</h3>
            <div className="price-value">
              Free<span>for non-commercial projects</span>
            </div>
            <p>Browser installation. Full dashboard. All reviewers.</p>
            <a href="/get-started?purpose=noncommercial">
              Start free <span aria-hidden="true">→</span>
            </a>
          </article>
          <article className="price-option">
            <h3>Commercial use</h3>
            <div className="price-value">
              $5<span>per GitHub account / month</span>
            </div>
            <p>The full product. No minimum spend.</p>
            <p className="price-example">
              Example: 10 active PR authors = $50/month. Read-only viewers and
              Dependabot are free.
            </p>
            <a href="/get-started?purpose=commercial">
              Start 14-day trial <span aria-hidden="true">→</span>
            </a>
          </article>
        </div>
        <p className="trial-note">
          No card required. Your commercial trial starts with your first real
          review, so setup doesn’t use up trial time. AWS costs and provider
          subscriptions are separate.
        </p>
        <div className="faq">
          <details>
            <summary>Which accounts need a license?</summary>
            <p>
              Each GitHub account that authors a commercial PR MAR reviews,
              whether used by a person, an agent or a service. Count it once
              across repositories and linked AWS installations. People who only
              read results and genuine Dependabot reviews do not need a seat.
            </p>
          </details>
          <details>
            <summary>What happens when the trial ends?</summary>
            <p>
              New commercial reviews pause until you purchase a license. Reviews
              already running finish, and your dashboard and past results remain
              available. Payment resumes reviews without reinstalling. There are
              no automatic charges; AWS charges can continue while your
              installation remains.
            </p>
          </details>
          <details>
            <summary>Does my code go through MAR’s servers?</summary>
            <p>
              No. The review workflow runs in your AWS account and sends code
              directly to your connected AI providers. MAR’s website handles
              your account and commercial license, not your repositories or
              provider credentials.
            </p>
          </details>
          <details>
            <summary>What do I need to get started?</summary>
            <p>
              An AWS account you can deploy into, access to your GitHub
              repositories, and your connected AI reviewer subscriptions. Codex
              is the default for normalizing and consolidating findings, or you
              can choose any other connected provider for those stages.
              Installation happens in your browser.
            </p>
          </details>
        </div>
      </section>
    </section>
  );
}
