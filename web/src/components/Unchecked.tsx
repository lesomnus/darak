import { SESSION_UNCHECKED } from '../api'
import type { Branding } from '../types'

/**
 * In place of everything else while nobody can say whether there is a session.
 *
 * No sign-in form: a password would be taken and the next click would fail on
 * the same thing. It looks like the sign-in page because it stands where that
 * would, and is a form because that is what gives it the look.
 */
export function Unchecked({
  brand,
  asking,
  onRetry,
}: {
  brand: Branding
  asking: boolean
  onRetry: () => void
}) {
  return (
    <section className="login">
      <form
        onSubmit={(ev) => {
          ev.preventDefault()
          onRetry()
        }}
      >
        <h1>{brand.name}</h1>
        <p role="alert">{SESSION_UNCHECKED}</p>
        <button type="submit" disabled={asking}>
          {asking ? '확인 중…' : '다시 시도'}
        </button>
      </form>
    </section>
  )
}
