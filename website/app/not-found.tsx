export default function NotFound() {
  return (
    <section className="setup" data-not-found="true">
      <h1>Page not found.</h1>
      <p className="lead">
        The page may have moved, or the address may be incorrect.
      </p>
      <a className="button" href="/">
        Return to home
      </a>
    </section>
  );
}
