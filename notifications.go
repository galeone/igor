/*
Copyright 2016-2023 Paolo Galeone. All right reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package igor

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lib/pq"
)

// notifier is the connection that receives the notifications: one for a Database and its clones
type notifier struct {
	connectionString string

	mu        sync.Mutex // guards the fields below
	listener  *pq.Listener
	callbacks map[string]func(...string)
}

// callback returns the function registered for channel, or nil
func (n *notifier) callback(channel string) func(...string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.callbacks[channel]
}

// connected returns the listener, or nil before the first Listen
func (n *notifier) connected() *pq.Listener {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.listener
}

// dispatch calls the callbacks of the notifications, forever
func (db *Database) dispatch(listener *pq.Listener) {
	for {
		select {
		case notification := <-listener.Notify:
			// nil after the connection was lost and established again
			if notification == nil {
				continue
			}
			if callback := db.notifier.callback(notification.Channel); callback != nil {
				go callback(notification.Extra)
			} else {
				db.printLog(fmt.Sprintf("Unhandled notification on channel %s with payload %s. Callback not registered\n", notification.Channel, notification.Extra))
			}
		case <-time.After(90 * time.Second):
			go func() {
				if err := listener.Ping(); err != nil {
					db.printLog(fmt.Sprintf("Error checking the connection of the notifications: %s\n", err))
				}
			}()
		}
	}
}

// Listen executes `LISTEN channel`. Uses f to handle received notifications on channel.
// Each notification calls f in its own goroutine: f must be safe for concurrent use.
// On error logs error messages (if a logs exists)
func (db *Database) Listen(channel string, f func(payload ...string)) error {
	db = db.clone()
	n := db.notifier
	n.mu.Lock()
	// Create a new listener only if Listen is called for the first time
	if n.listener == nil {
		n.callbacks = make(map[string]func(...string))
		n.listener = pq.NewListener(n.connectionString, 10*time.Second, time.Minute, func(_ pq.ListenerEventType, err error) {
			if err != nil {
				db.printLog(err.Error())
			}
		})
		// detach event handler
		go db.dispatch(n.listener)
	}
	listener := n.listener
	if _, alreadyIn := n.callbacks[channel]; alreadyIn {
		n.mu.Unlock()
		return errors.New("Already subscribed to channel " + channel)
	}
	// registered before LISTEN: a notification can arrive before Listen returns
	n.callbacks[channel] = f
	n.mu.Unlock()

	if err := listener.Listen(channel); err != nil {
		n.mu.Lock()
		delete(n.callbacks, channel)
		n.mu.Unlock()
		return err
	}
	return nil
}

// Unlisten executes `UNLISTEN channel`. Unregister function f, that was registered with Listen(channel ,f).
func (db *Database) Unlisten(channel string) error {
	n := db.notifier
	listener := n.connected()
	if listener == nil {
		return errors.New("you must create a new listener first, calling Listen(channel)")
	}

	if channel == "*" {
		if err := listener.UnlistenAll(); err != nil {
			return err
		}
		n.mu.Lock()
		clear(n.callbacks)
		n.mu.Unlock()
		return nil
	}
	if err := listener.Unlisten(channel); err != nil {
		return err
	}
	n.mu.Lock()
	delete(n.callbacks, channel)
	n.mu.Unlock()
	return nil
}

// UnlistenAll executes `UNLISTEN *`. Thus do not receive any notification from any channel
func (db *Database) UnlistenAll() error {
	return db.Unlisten("*")
}

// Notify sends a notification on channel, optional payloads are joined together and comma separated
func (db *Database) Notify(channel string, payload ...string) error {
	pl := strings.Join(payload, ",")
	if len(pl) > 0 {
		return db.Exec("SELECT pg_notify(?, ?)", channel, pl)
	}
	return db.Exec("NOTIFY " + handleIdentifier(channel))
}
