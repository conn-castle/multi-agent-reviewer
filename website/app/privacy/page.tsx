import type { Metadata } from "next";

export const metadata: Metadata = { title: "Privacy policy" };
export default function Privacy() {
  return (
    <section className="setup">
      <a className="back" href="/">
        ← Back to home
      </a>
      <h1>Privacy Policy</h1>
      <p className="lead">
        The website&apos;s privacy policy is being prepared before public
        launch.
      </p>
      <div className="notice">
        <strong>A final policy is not published yet.</strong>
        <p>
          The public website handles website account information and contact
          messages. Your repository content and reviewer credentials belong in
          your own AWS installation and its connected AI providers.
        </p>
        <p>
          Connected installations also report their installed GitHub account’s
          public ID, username and account type, and their public dashboard
          address, so your account can identify and open each installation.
        </p>
        <p>
          <a href="/contact">Ask a privacy question</a>
        </p>
      </div>
    </section>
  );
}
