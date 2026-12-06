"use client";

import { useState } from "react";
import { contactTopics } from "../lib/contact";

export default function ContactForm() {
  const [sending, setSending] = useState(false);
  const [sent, setSent] = useState(false);
  const [topic, setTopic] = useState("");
  const [message, setMessage] = useState("");
  const [error, setError] = useState(false);
  return (
    <form
      id="contact-form"
      className="contact-form"
      onSubmit={async (event) => {
        event.preventDefault();
        if (sending || sent) return;
        const form = event.currentTarget;
        const values = Object.fromEntries(new FormData(form));
        setSending(true);
        setError(false);
        setMessage("Sending your message…");
        try {
          const response = await fetch("/api/contact", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify(values),
            signal: AbortSignal.timeout(20000),
          });
          const result = await response.json();
          if (!response.ok || result.ok !== true) {
            setError(true);
            setMessage(
              (typeof result.message === "string"
                ? result.message
                : "Your message was not sent. Please try again.") +
                (typeof result.errorId === "string"
                  ? " Error ID: " + result.errorId
                  : ""),
            );
          } else {
            setSent(true);
            setMessage("Your message has been sent.");
          }
        } catch {
          setError(true);
          setMessage(
            "We could not confirm whether your message was sent. Check your connection before trying again; retrying may send it twice.",
          );
        } finally {
          setSending(false);
        }
      }}
    >
      <div className="contact-field-row">
        <label className="contact-field">
          <span>
            Name{" "}
            <span className="required-mark" aria-hidden="true">
              *
            </span>
          </span>
          <input
            type="text"
            name="name"
            autoComplete="name"
            minLength={2}
            maxLength={80}
            required
            disabled={sending || sent}
          />
        </label>
        <label className="contact-field">
          <span>
            Email{" "}
            <span className="required-mark" aria-hidden="true">
              *
            </span>
          </span>
          <input
            type="email"
            name="email"
            autoComplete="email"
            maxLength={254}
            required
            disabled={sending || sent}
          />
        </label>
      </div>
      <label className="contact-field">
        <span>
          What can we help with?{" "}
          <span className="required-mark" aria-hidden="true">
            *
          </span>
        </span>
        <select
          name="topic"
          required
          value={topic}
          data-empty={topic === "" ? "true" : "false"}
          onChange={(event) => setTopic(event.target.value)}
          disabled={sending || sent}
        >
          <option value="" disabled>
            Select a topic
          </option>
          {contactTopics.map((item) => (
            <option key={item}>{item}</option>
          ))}
        </select>
      </label>
      <label className="contact-field">
        <span>
          Message{" "}
          <span className="required-mark" aria-hidden="true">
            *
          </span>
        </span>
        <textarea
          name="message"
          rows={7}
          minLength={20}
          maxLength={4000}
          placeholder="Tell us what you’re working on and how we can help."
          required
          disabled={sending || sent}
        />
      </label>
      <div
        aria-hidden="true"
        style={{
          position: "absolute",
          left: "-10000px",
          width: "1px",
          height: "1px",
          overflow: "hidden",
          opacity: 0,
          pointerEvents: "none",
        }}
      >
        <label htmlFor="contact-website">Website</label>
        <input
          id="contact-website"
          type="text"
          name="website"
          tabIndex={-1}
          autoComplete="off"
          defaultValue=""
          disabled={sending || sent}
        />
      </div>
      <div className="contact-submit-row">
        <button className="button" type="submit" disabled={sending || sent}>
          {sending ? (
            "Sending…"
          ) : sent ? (
            "Message sent"
          ) : (
            <>
              Send message <span aria-hidden="true">→</span>
            </>
          )}
        </button>
        <p
          className="contact-form-status"
          role={error ? "alert" : "status"}
          aria-live="polite"
        >
          {message}
        </p>
      </div>
      <p className="contact-reply-note">
        All fields are required. We typically reply within 1–2 business days.
      </p>
    </form>
  );
}
