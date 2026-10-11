import type { Metadata } from "next";
import ContactForm from "../../components/ContactForm";

export const metadata: Metadata = { title: "Contact" };
export default function Contact() {
  return (
    <section className="contact-main">
      <div className="contact-intro">
        <a className="back" href="/">
          ← Back to home
        </a>
        <p className="eyebrow">Contact</p>
        <h1>Talk to the people building MAR.</h1>
        <p className="lead">
          Product questions, billing, partnerships, and privacy go directly to
          the Multi-Agent Reviewer team.
        </p>
        <div className="contact-note">
          <p className="contact-note-label">Before you send</p>
          <p>
            Include a relevant error ID when reporting a problem. Never send
            passwords, API keys, payment-card details, or private source code.
          </p>
        </div>
        <a
          className="contact-issue-link"
          href="https://github.com/conn-castle/multi-agent-reviewer/issues"
          target="_blank"
          rel="noopener noreferrer"
        >
          Reporting a reproducible bug? Open a GitHub issue{" "}
          <span aria-hidden="true">↗</span>
        </a>
      </div>
      <section
        className="contact-form-card"
        aria-labelledby="contact-form-title"
      >
        <p className="eyebrow">Get in touch</p>
        <h2 id="contact-form-title">How can we help?</h2>
        <ContactForm />
      </section>
    </section>
  );
}
