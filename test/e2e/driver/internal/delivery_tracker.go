package internal

import (
	"sync"
)

// TODO:
// For now, recipients will be usernames, but it really should be connectionIds (userDevices aka. destinations).
// The test driver could actually know of the connectionIds: see WSGW_ACK_NEW_CONN_WITH_CONN_ID (AckNewConnWithConnId)
type deliveryTracker struct {
	pendingDeliveries map[string]*message
	lock              sync.RWMutex
	notifyEmpty       func()
}

func newDeliveryTracker() *deliveryTracker {
	return &deliveryTracker{
		pendingDeliveries: map[string]*message{},
		lock:              sync.RWMutex{},
	}
}

func (mr *deliveryTracker) get(msgId string) *message {
	mr.lock.Lock()
	defer mr.lock.Unlock()

	msg, has := mr.pendingDeliveries[msgId]

	if !has {
		return nil
	}

	return msg
}

// Returns the message, if it was delivered to all recipients
func (mr *deliveryTracker) markDelivered(msgId string, recipient recipientName) *message {
	mr.lock.Lock()
	defer mr.lock.Unlock()

	defer func() {
		if mr.notifyEmpty != nil && len(mr.pendingDeliveries) == 0 {
			mr.notifyEmpty()
		}
	}()

	msg, has := mr.pendingDeliveries[msgId]
	if !has {
		return nil
	}

	updatedRecipList := []recipientName{}
	for _, recip := range msg.recipients {
		if recip == recipient {
			continue
		}
		updatedRecipList = append(updatedRecipList, recip)
	}

	if len(updatedRecipList) == 0 {
		delete(mr.pendingDeliveries, msgId)
		return msg
	}

	msg.recipients = updatedRecipList
	mr.pendingDeliveries[msgId] = msg

	return nil
}

func (mr *deliveryTracker) watchDraining(notifyEmpty func()) {
	mr.lock.Lock()
	defer mr.lock.Unlock()

	if len(mr.pendingDeliveries) == 0 {
		notifyEmpty()
	}

	mr.notifyEmpty = notifyEmpty
}

func (mr *deliveryTracker) drainPending() []*message {
	mr.lock.Lock()
	defer mr.lock.Unlock()

	drained := make([]*message, 0, len(mr.pendingDeliveries))
	for msgId, msg := range mr.pendingDeliveries {
		drained = append(drained, msg)
		delete(mr.pendingDeliveries, msgId)
	}

	return drained
}
