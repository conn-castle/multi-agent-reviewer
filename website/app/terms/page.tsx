import type { Metadata } from "next";

export const metadata: Metadata = {
  title: "Terms of Service",
  description:
    "License tiers, commercial seat pricing, trial, proration, cancellation, third-party AI provider responsibilities, and liability terms for Multi-Agent Reviewer.",
};

export default function Terms() {
  return (
    <section className="setup legal-document">
      <a className="back" href="/">
        ← Back to home
      </a>
      <h1>Terms of Service</h1>
      <p className="lead">
        These Terms of Service govern your use of the Multi-Agent Reviewer
        website, commercial trials, paid licenses, and self-hosted software
        provided by Conn Castle Studios.
      </p>
      <p className="legal-meta">
        Effective date: November 28, 2026 · Conn Castle Studios
      </p>

      <div className="notice">
        <strong>Summary</strong>
        <p>
          Non-commercial self-hosted use is free under the{" "}
          <a
            href="https://github.com/conn-castle/multi-agent-reviewer/blob/main/LICENSE"
            target="_blank"
            rel="noopener noreferrer"
          >
            Multi-Agent Reviewer Source-Available License
          </a>
          . Commercial use includes a 14-day no-card trial and is billed at $5
          USD per licensed GitHub PR author account per month via Stripe. You
          run MAR in your own AWS account and remain responsible for your AWS
          costs and third-party AI provider subscriptions.
        </p>
      </div>

      <nav className="legal-toc" aria-label="On this page">
        <p className="legal-toc-heading">Contents</p>
        <ol>
          <li>
            <a href="#terms-agreement">Agreement and software license</a>
          </li>
          <li>
            <a href="#terms-tiers">Non-commercial and commercial use</a>
          </li>
          <li>
            <a href="#terms-restrictions">License restrictions</a>
          </li>
          <li>
            <a href="#terms-third-party">
              Your AWS account and third-party AI providers
            </a>
          </li>
          <li>
            <a href="#terms-billing">
              Commercial trial, billing, seat changes, and cancellation
            </a>
          </li>
          <li>
            <a href="#terms-warranty">Disclaimer of warranties</a>
          </li>
          <li>
            <a href="#terms-liability">Limitation of liability</a>
          </li>
          <li>
            <a href="#terms-general">Suspension, changes, and contact</a>
          </li>
        </ol>
      </nav>

      <section aria-labelledby="terms-agreement">
        <h2 id="terms-agreement">1. Agreement and software license</h2>
        <p>
          By creating a MAR account, installing the software, or purchasing a
          commercial license at{" "}
          <a href="https://multiagentreviewer.com">multiagentreviewer.com</a>,
          you agree to these Terms of Service and the Multi-Agent Reviewer
          Source-Available License (<code>LICENSE</code> in the repository)
          provided by Conn Castle Studios (“Licensor”, “we”, “us”). If you
          accept on behalf of an organization, you represent that you have
          authority to bind that organization.
        </p>
      </section>

      <section aria-labelledby="terms-tiers">
        <h2 id="terms-tiers">2. Non-commercial and commercial use</h2>
        <ul>
          <li>
            <strong>Installation:</strong> A single deployment of the software
            (such as a single AWS account installation).
          </li>
          <li>
            <strong>Non-Commercial Use (free):</strong> Use solely for personal,
            educational, open-source, or non-profit projects with no commercial
            purpose. Eligibility is evaluated per Installation: any Installation
            that reviews any commercial repository is Commercial Use in its
            entirety.
          </li>
          <li>
            <strong>Commercial Use:</strong> Any use other than Non-Commercial
            Use, including evaluating or reviewing repositories for a business,
            organization, paid product, client engagement, or revenue-generating
            or commercial-purpose activity, regardless of revenue level (there
            is no revenue threshold or pre-revenue exception).
          </li>
          <li>
            <strong>Seat counting:</strong> Commercial licenses are billed per
            GitHub account that authors commercial pull requests reviewed by MAR
            (whether human, agent, or automation account), counted once across
            repositories and linked AWS installations. Read-only viewers and
            genuine GitHub Dependabot pull requests do not require a paid seat.
          </li>
        </ul>
      </section>

      <section aria-labelledby="terms-restrictions">
        <h2 id="terms-restrictions">3. License restrictions</h2>
        <p>
          Unless expressly authorized in writing by Conn Castle Studios, you may
          not:
        </p>
        <ul>
          <li>
            Redistribute, resell, sublicense, rent, lease, or offer MAR (or any
            modified version) as a hosted, managed, or multi-tenant service for
            third parties.
          </li>
          <li>
            Bypass, disable, tamper with, or circumvent license verification,
            trial enforcement, or usage-accounting mechanisms.
          </li>
          <li>
            Remove, obscure, or alter copyright notices, the License text, or
            third-party attribution notices in <code>docs/redistribution/</code>
            .
          </li>
        </ul>
      </section>

      <section aria-labelledby="terms-third-party">
        <h2 id="terms-third-party">
          4. Your AWS account and third-party AI providers
        </h2>
        <p>
          MAR runs inside your own AWS account. You are solely responsible for
          provisioning, securing, backing up, and paying for all AWS resources
          and usage incurred by your installation.
        </p>
        <p>
          Upstream AI provider CLIs and services (such as Codex, Claude,
          Antigravity, Grok, and Muse) are acquired and connected separately
          inside your AWS account. You are solely responsible for maintaining
          your own provider accounts, credentials, and subscriptions and for
          complying with each provider’s terms of service, acceptable-use
          policies, rate limits, and fees. These Terms grant no rights to any
          third-party AI provider software or service.
        </p>
      </section>

      <section aria-labelledby="terms-billing">
        <h2 id="terms-billing">
          5. Commercial trial, billing, seat changes, and cancellation
        </h2>
        <ul>
          <li>
            <strong>14-day free commercial trial:</strong> New MAR accounts
            receive one 14-day commercial trial with no credit card required.
            The trial starts upon the first qualifying commercial review and
            shares its earliest start date across linked commercial
            installations. There is no automatic charge when the trial ends; new
            commercial reviews pause until you purchase a license.
          </li>
          <li>
            <strong>Pricing:</strong> Paid commercial licenses cost{" "}
            <strong>$5 USD per licensed GitHub account per month</strong> with
            no minimum seat count. Initial checkout is completed through Stripe
            Checkout, and payment methods, invoices, and billing details are
            managed through the Stripe Billing Portal.
          </li>
          <li>
            <strong>Adding seats:</strong> Adding paid capacity beyond your
            current paid seat count during a billing cycle is charged on a
            prorated basis for the remainder of the current billing period using
            the quote confirmed before purchase.
          </li>
          <li>
            <strong>Removing or reassigning seats:</strong> Removing an assigned
            GitHub account updates assignments immediately and keeps that
            already-paid capacity available to reassign to another GitHub
            account at $0 through the end of the current billing period. Seat
            quantity reductions take effect at the next billing renewal with{" "}
            <strong>no proration credit or refund</strong> for unused time in
            the current period.
          </li>
          <li>
            <strong>Cancellation:</strong> You may cancel your subscription at
            any time from your account billing settings. Cancellation takes
            effect at the end of your current paid billing period, and paid
            access continues through that date.
          </li>
          <li>
            <strong>No refunds &amp; taxes:</strong> Except where required by
            applicable law, all subscription and proration fees are
            non-refundable and non-creditable. Prices exclude applicable taxes,
            duties, or levies, which are your responsibility.
          </li>
          <li>
            <strong>Failed renewals:</strong> If a renewal payment fails, MAR
            provides a 14-day payment recovery window while keeping your covered
            access active. If payment is not recovered within 14 days, new
            commercial reviews pause until payment succeeds; running reviews
            finish and your AWS dashboard and review history remain available.
          </li>
        </ul>
      </section>

      <section aria-labelledby="terms-warranty">
        <h2 id="terms-warranty">6. Disclaimer of warranties</h2>
        <p>
          THE WEBSITE, LICENSING SERVICE, AND SOFTWARE ARE PROVIDED “AS IS” AND
          “AS AVAILABLE”, WITHOUT WARRANTY OF ANY KIND, EXPRESS OR IMPLIED,
          INCLUDING THE WARRANTIES OF MERCHANTABILITY, FITNESS FOR A PARTICULAR
          PURPOSE, TITLE, AND NON-INFRINGEMENT. WE DO NOT WARRANT THAT REVIEWS
          OR AI-GENERATED FINDINGS WILL BE ERROR-FREE, COMPLETE, OR
          UNINTERRUPTED.
        </p>
      </section>

      <section aria-labelledby="terms-liability">
        <h2 id="terms-liability">7. Limitation of liability</h2>
        <p>
          TO THE MAXIMUM EXTENT PERMITTED BY APPLICABLE LAW, IN NO EVENT SHALL
          CONN CASTLE STUDIOS OR ITS CONTRIBUTORS BE LIABLE FOR ANY INDIRECT,
          INCIDENTAL, SPECIAL, EXEMPLARY, CONSEQUENTIAL, OR PUNITIVE DAMAGES, OR
          ANY LOSS OF DATA, PROFITS, REVENUE, OR BUSINESS INTERRUPTION, ARISING
          OUT OF OR IN CONNECTION WITH THESE TERMS, THE SOFTWARE, OR YOUR USE OR
          INABILITY TO USE THEM, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH
          DAMAGES.
        </p>
        <p>
          TO THE MAXIMUM EXTENT PERMITTED BY APPLICABLE LAW, OUR AGGREGATE
          LIABILITY ARISING OUT OF OR RELATING TO THESE TERMS OR THE SERVICE
          WILL NOT EXCEED THE GREATER OF THE AMOUNTS YOU PAID TO CONN CASTLE
          STUDIOS FOR MAR IN THE TWELVE (12) MONTHS PRECEDING THE CLAIM OR FIFTY
          U.S. DOLLARS ($50 USD).
        </p>
      </section>

      <section aria-labelledby="terms-general">
        <h2 id="terms-general">8. Suspension, changes, and contact</h2>
        <p>
          We may suspend or terminate commercial access or website accounts for
          material breach of these Terms (including license-check tampering or
          non-payment). We may update these Terms from time to time by posting
          revised terms here with an updated effective date; continued use after
          the effective date constitutes acceptance.
        </p>
        <p>
          See our <a href="/privacy">Privacy Policy</a> for how website and
          licensing data is handled, or <a href="/contact">contact our team</a>{" "}
          with questions about licensing or these Terms.
        </p>
      </section>
    </section>
  );
}
