import type { Metadata } from "next";

export const metadata: Metadata = { title: "Terms of service" };
export default function Terms() {
  return (
    <section className="setup">
      <a className="back" href="/">
        ← Back to home
      </a>
      <h1>Terms of Service</h1>
      <p className="lead">
        Commercial terms and license details will be published before purchasing
        is available.
      </p>
      <div className="notice">
        <strong>Purchasing is not available yet.</strong>
        <p>
          There is no checkout or automatic subscription charge on this website.
          Creating a website account does not start a trial or grant a
          commercial license.
        </p>
        <p>
          <a href="/contact">Ask about licensing</a>
        </p>
      </div>
    </section>
  );
}
