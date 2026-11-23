export default function AuthUnavailable() {
  return (
    <div className="notice" role="alert">
      <div>
        <strong>Website sign-in is currently unavailable.</strong>
        <p>
          The website&apos;s authentication service could not be reached or has
          not been configured. You can browse the website; please try signing in
          again later.
        </p>
      </div>
      <p className="actions">
        <a href="/contact">Report a problem</a>
      </p>
    </div>
  );
}
