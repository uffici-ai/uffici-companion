// Package testwait holds the one bound a test waits for something that must
// happen: a frame, a callback, a deadline loop, an operation's context, an
// option that waits, and the "it did not take this long" ceiling on a timing.
//
// A release's Check runs the suite on a shared, loaded runner, where a wait of
// a few seconds that is generous on a laptop expires before the thing it waits
// for — and a red Check leaves a tagged release with no files. So every such
// wait takes Eventually, which costs nothing while the test passes; only a
// window that must stay QUIET (nothing may happen within it) keeps a literal,
// in milliseconds. Enforced by this package's test over every test file, for
// the shapes it lists; a duration handed to a helper of another name is the
// reviewer's to catch.
package testwait

import "time"

// Eventually is how long a test waits for something that must happen.
const Eventually = 30 * time.Second
