"use client";

export default function ErrorPage({
  error,
  reset,
}: {
  error: Error & { digest?: string };
  reset: () => void;
}) {
  return (
    <section className="setup">
      <h1>We couldn&apos;t load this page.</h1>
      <p className="lead">
        Please try again. If the problem continues, include the error ID when
        you contact us.
      </p>
      {error.digest && <p>Error ID: {error.digest}</p>}
      <div className="actions">
        <button className="button" onClick={reset}>
          Try again
        </button>
        <a href="/contact">Contact</a>
      </div>
    </section>
  );
}
